package storage

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/ssg2526/shunyaDB/internal/compaction"
	"github.com/ssg2526/shunyaDB/internal/constants"
	"github.com/ssg2526/shunyaDB/internal/iterator"
	"github.com/ssg2526/shunyaDB/internal/memtable"
	"github.com/ssg2526/shunyaDB/internal/sstable"
)

// hookMemtable runs a callback when a read reaches it, to stop that read at a
// known point: after it has chosen its snapshot.
type hookMemtable struct {
	memtable.Memtable
	onGet, onIterate func()
}

func (h hookMemtable) Get(key []byte, lsn constants.LsnType) ([]byte, constants.LookupResult) {
	if h.onGet != nil {
		h.onGet()
	}
	return h.Memtable.Get(key, lsn)
}

func (h hookMemtable) NewRawIterator() iterator.Iterator {
	if h.onIterate != nil {
		h.onIterate()
	}
	return h.Memtable.NewRawIterator()
}

// addHook puts an empty hooked memtable at the old end of the memtable queue, so
// a Get consults it after the others and before it looks at any SST.
func addHook(s *Storage, hook hookMemtable) {
	hook.Memtable = memtable.NewMemtable(memtable.SKIPLIST)
	queue := append([]memtable.Memtable{hook}, *s.mtQPtr.Load()...)
	s.mtQPtr.Store(&queue)
}

func removeHook(s *Storage) {
	queue := append([]memtable.Memtable(nil), (*s.mtQPtr.Load())[1:]...)
	s.mtQPtr.Store(&queue)
}

// compactAll merges everything in L0 and L1 into L1.
func compactAll(t *testing.T, s *Storage, targetFileSize uint64) {
	t.Helper()
	runCompaction(t, s, &compaction.Plan{
		InputLevel: 0, OutputLevel: 1,
		InputFileNums: levelFileNums(s, 0), OutputFileNums: levelFileNums(s, 1),
		DropTombstones: true, TargetFileSize: targetFileSize,
	})
}

// A Get that is between choosing its snapshot and pinning a version must still
// find its value after a compaction has merged newer writes over it.
func TestGetKeepsSnapshotAcrossCompaction(t *testing.T) {
	cases := []struct {
		name  string
		later kv
	}{
		{name: "overwritten", later: kv{key: "k", val: "new"}},
		{name: "deleted", later: kv{key: "k", del: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newManualStorage(t)
			var lsn constants.LsnType
			flushL0(t, s, &lsn, kv{key: "k", val: "old"})
			compactAll(t, s, 1<<30)

			paused, resume := make(chan struct{}), make(chan struct{})
			addHook(s, hookMemtable{onGet: func() {
				close(paused)
				<-resume
			}})
			defer removeHook(s)

			var got []byte
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				got, err = s.Get([]byte("k"))
			}()
			<-paused

			flushL0(t, s, &lsn, tc.later)
			compactAll(t, s, 1<<30)
			close(resume)
			within(t, 5*time.Second, "Get", func() { <-done })

			if err != nil || string(got) != "old" {
				t.Fatalf(`Get = %q, %v; want "old" as of when it started`, got, err)
			}
		})
	}
}

// A Range must hold its snapshot for as long as it runs.
func TestRangeHoldsItsSnapshot(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType
	flushL0(t, s, &lsn, kv{key: "k", val: "old"})
	start := lsn

	addHook(s, hookMemtable{onIterate: func() {
		s.visibleLsn.Store(uint64(start + 5)) // writes arrive while it runs
		if got := s.oldestSnapshot(); got != start {
			t.Errorf("oldest snapshot during Range = %d, want %d", got, start)
		}
	}})
	defer removeHook(s)

	if resp := s.Range(nil, nil, 10); resp.Err != nil {
		t.Fatal(resp.Err)
	}
	if got := s.oldestSnapshot(); got != start+5 {
		t.Fatalf("oldest snapshot after Range = %d, want %d: it was not released", got, start+5)
	}
}

// Several snapshots held over random writes and compactions each keep seeing
// exactly the data as it was when they were taken. Once they are released, the
// old versions are dropped.
func TestCompactionKeepsVersionsForSnapshots(t *testing.T) {
	s := newManualStorage(t)
	seed := uint64(rand.Int64())
	t.Logf("seed=%d", seed)
	r := rand.New(rand.NewPCG(seed, seed))

	type snapshot struct {
		lsn   constants.LsnType
		model map[string][]byte
	}
	var held []snapshot
	var lsn constants.LsnType
	model := map[string][]byte{}
	const numKeys = 200
	key := func(i int) string { return fmt.Sprintf("key-%05d", i) }

	// read as a request holding this snapshot would
	check := func(snap snapshot, when string) {
		t.Helper()
		latest := s.visibleLsn.Load()
		defer s.visibleLsn.Store(latest)
		s.visibleLsn.Store(uint64(snap.lsn))
		for i := range numKeys {
			k := key(i)
			if got, want := get(t, s, []byte(k)), snap.model[k]; !bytes.Equal(got, want) {
				t.Fatalf("%s: Get(%q) at LSN %d = %.30q, want %.30q (seed=%d)", when, k, snap.lsn, got, want, seed)
			}
		}
		got := scanAll(t, s, nil, nil, 37, snap.lsn)
		want := expectedRange(snap.model, nil, nil)
		if len(got) != len(want) {
			t.Fatalf("%s: range at LSN %d has %d entries, want %d (seed=%d)", when, snap.lsn, len(got), len(want), seed)
		}
		for i := range got {
			if !bytes.Equal(got[i].Value, want[i]) {
				t.Fatalf("%s: range at LSN %d entry %d = %.30q, want %.30q (seed=%d)", when, snap.lsn, i, got[i].Value, want[i], seed)
			}
		}
	}

	for round := range 12 {
		var entries []kv
		for i := range 300 {
			k := key(r.IntN(numKeys))
			if r.IntN(100) < 25 {
				entries = append(entries, kv{key: k, del: true})
				delete(model, k)
			} else {
				v := fmt.Sprintf("v-%d-%d-%s", round, i, bytes.Repeat([]byte("x"), r.IntN(100)))
				entries = append(entries, kv{key: k, val: v})
				model[k] = []byte(v)
			}
		}
		flushL0(t, s, &lsn, entries...)

		if round%2 == 0 {
			copied := map[string][]byte{}
			for k, v := range model {
				copied[k] = v
			}
			if got := s.acquireSnapshot(); got != lsn {
				t.Fatalf("acquireSnapshot = %d, want %d", got, lsn)
			}
			held = append(held, snapshot{lsn: lsn, model: copied})
		}

		compactAll(t, s, 2*sstable.SSTABLE_BLOCK_SIZE_BYTES)
		for _, snap := range held {
			check(snap, fmt.Sprintf("round %d", round))
		}
		check(snapshot{lsn: lsn, model: model}, fmt.Sprintf("round %d latest", round))
	}

	for _, snap := range held {
		s.releaseSnapshot(snap.lsn)
	}
	flushL0(t, s, &lsn, kv{key: "zzz", val: "last"})
	model["zzz"] = []byte("last")
	compactAll(t, s, 1<<30)

	entries := 0
	for _, fn := range levelFileNums(s, 1) {
		entries += len(fileContents(t, s, fn))
	}
	if entries != len(model) {
		t.Fatalf("with no snapshots held, compaction left %d entries for %d live keys (seed=%d)", entries, len(model), seed)
	}
}

// Many retained versions of one key must stay in one output file, however small
// the target size is.
func TestCompactionDoesNotSplitAKeyAcrossFiles(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType
	big := func(tag string) string {
		return tag + string(bytes.Repeat([]byte("x"), sstable.SSTABLE_BLOCK_SIZE_BYTES))
	}

	var held []constants.LsnType
	for i := range 4 {
		tag := fmt.Sprint(i)
		flushL0(t, s, &lsn, kv{key: "a", val: big(tag)}, kv{key: "k", val: big(tag)}, kv{key: "z", val: big(tag)})
		held = append(held, s.acquireSnapshot())
	}
	defer func() {
		for _, h := range held {
			s.releaseSnapshot(h)
		}
	}()
	compactAll(t, s, 1)

	files := levelFiles(s, 1)
	if len(files) != 3 {
		t.Fatalf("got %d output files, want one per key", len(files))
	}
	for i := 1; i < len(files); i++ {
		if bytes.Compare(files[i-1].MaxKey, files[i].MinKey) >= 0 {
			t.Fatalf("files %d and %d share keys: %q >= %q", files[i-1].SstFileNum, files[i].SstFileNum, files[i-1].MaxKey, files[i].MinKey)
		}
	}
	for i, h := range held {
		s.visibleLsn.Store(uint64(h))
		expectGet(t, s, h, "k", []byte(big(fmt.Sprint(i))))
	}
	s.visibleLsn.Store(uint64(lsn))
}
