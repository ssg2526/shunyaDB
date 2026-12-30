package storage

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/common"
)

// within fails the test if f does not return in d, instead of hanging the run.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %v", what, d)
	}
}

// reopen closes s and starts a new storage on the same directories, as a process
// restart would.
func reopen(t *testing.T, s *Storage) *Storage {
	t.Helper()
	within(t, 10*time.Second, "Close", s.Close)
	s2, err := InitStorage()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { within(t, 10*time.Second, "Close", s2.Close) })
	return s2
}

func TestCloseRejectsLaterWrites(t *testing.T) {
	s := newTestStorage(t)
	put(s, []byte("k"), []byte("v"))

	within(t, 10*time.Second, "Close", s.Close)

	if err := s.Put([]byte("k2"), []byte("v")); err == nil {
		t.Fatal("Put after Close succeeded")
	}
	if err := s.Del([]byte("k")); err == nil {
		t.Fatal("Del after Close succeeded")
	}
}

// Close while writers are busy: every writer must get an answer, nothing may
// hang, and -race must stay quiet.
func TestCloseWithConcurrentWriters(t *testing.T) {
	s := newTestStorage(t)

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := 0; ; i++ {
				if err := s.Put(fmt.Appendf(nil, "w%d-%06d", g, i), bytes.Repeat([]byte("v"), 100)); err != nil {
					return // closed
				}
			}
		})
	}

	time.Sleep(200 * time.Millisecond) // let flushes and compactions get going
	within(t, 10*time.Second, "Close", s.Close)
	within(t, 10*time.Second, "writers after Close", wg.Wait)
}

// Everything acknowledged before Close is there after a restart: flushed SSTs,
// compacted levels and writes that were only in the WAL.
func TestRestartRecoversData(t *testing.T) {
	s := newTestStorage(t)

	seed := uint64(rand.Int64())
	t.Logf("seed=%d", seed)
	r := rand.New(rand.NewPCG(seed, seed))
	model := map[string][]byte{}
	write := func(s *Storage, n int) {
		for i := range n {
			k := fmt.Sprintf("key-%05d", r.IntN(3000))
			if r.IntN(100) < 75 {
				v := fmt.Appendf(nil, "val-%d-%s", i, bytes.Repeat([]byte("x"), r.IntN(100)))
				put(s, []byte(k), v)
				model[k] = v
			} else {
				del(s, []byte(k))
				delete(model, k)
			}
		}
	}
	check := func(s *Storage, when string) {
		t.Helper()
		for i := range 3000 {
			k := fmt.Sprintf("key-%05d", i)
			if got, want := get(t, s, []byte(k)), model[k]; !bytes.Equal(got, want) {
				t.Fatalf("%s: Get(%q) = %.30q, want %.30q (seed=%d)", when, k, got, want, seed)
			}
		}
		got := scanAll(t, s, nil, nil, 97, 0)
		want := expectedRange(model, nil, nil)
		if len(got) != len(want) {
			t.Fatalf("%s: range returned %d entries, model has %d (seed=%d)", when, len(got), len(want), seed)
		}
		for i := range got {
			if !bytes.Equal(got[i].Value, want[i]) {
				t.Fatalf("%s: range entry %d (%q) = %.30q, want %.30q (seed=%d)", when, i, got[i].Key, got[i].Value, want[i], seed)
			}
		}
	}

	write(s, 20_000) // several flushes and compactions, and a memtable that is only in the WAL
	waitIdle(t, s)
	write(s, 500) // writes that are certainly not flushed yet
	s = reopen(t, s)
	check(s, "after first restart")

	// new writes after a restart must continue the LSN sequence: if they reused
	// replayed LSNs, the next restart would lose or reorder them
	write(s, 5_000)
	s = reopen(t, s)
	check(s, "after second restart")
}

// A compaction that is still running when Close is called must not drop data:
// every write that was acknowledged before Close has to be there after a restart.
func TestCloseDuringCompactionKeepsAcknowledgedWrites(t *testing.T) {
	s := newTestStorage(t)

	var mu sync.Mutex
	acked := map[string][]byte{}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := 0; ; i++ {
				k, v := fmt.Sprintf("w%d-%06d", g, i), fmt.Appendf(nil, "v%d-%s", i, bytes.Repeat([]byte("x"), 100))
				if err := s.Put([]byte(k), v); err != nil {
					return // closed; this write may or may not have been applied
				}
				mu.Lock()
				acked[k] = v
				mu.Unlock()
			}
		})
	}

	time.Sleep(300 * time.Millisecond) // keep flushes and compactions busy
	// a new variable: the writer goroutines still read s
	s2 := reopen(t, s)
	within(t, 10*time.Second, "writers after Close", wg.Wait)

	missing := 0
	var example string
	for k, want := range acked {
		if got := get(t, s2, []byte(k)); !bytes.Equal(got, want) {
			if missing == 0 {
				example = k
			}
			missing++
		}
	}
	if missing > 0 {
		t.Fatalf("%d of %d acknowledged writes are missing after restart, e.g. %q", missing, len(acked), example)
	}
}

// A read that cannot reach an SST must report an error, not look like a missing key.
func TestReadErrorsAreReported(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType
	fn := flushL0(t, s, &lsn, kv{key: "k1", val: "a"}, kv{key: "k2", val: "b"})

	// restart so no cache holds the file open, then lose the file
	s = reopen(t, s)
	if err := os.Remove(filepath.Join(config.ShunyaConfigs.DataDir, fmt.Sprintf("%016d.sst", fn))); err != nil {
		t.Fatal(err)
	}

	if v, err := s.Get([]byte("k1")); err == nil {
		t.Fatalf("Get on a missing SST returned %q with no error", v)
	}
	if resp := s.Range(nil, nil, 10); resp.Err == nil {
		t.Fatalf("Range over a missing SST returned %d entries with no error", len(resp.Data))
	}
}
