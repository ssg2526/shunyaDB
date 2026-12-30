package storage

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/compaction"
)

const cleanerTicks = 200 * time.Millisecond

func sstOnDisk(fileNum uint64) bool {
	_, err := os.Stat(filepath.Join(config.ShunyaConfigs.DataDir, fmt.Sprintf("%016d.sst", fileNum)))
	return err == nil
}

func diskFiles(t *testing.T) []uint64 {
	t.Helper()
	entries, err := os.ReadDir(config.ShunyaConfigs.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	var nums []uint64
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".sst")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(name, 10, 64)
		if err != nil {
			t.Fatalf("unexpected file %s in data dir", e.Name())
		}
		nums = append(nums, n)
	}
	slices.Sort(nums)
	return nums
}

func liveFiles(s *Storage) []uint64 {
	var nums []uint64
	for _, level := range s.manifest.currentVersion.Levels {
		for _, m := range level {
			nums = append(nums, m.SstFileNum)
		}
	}
	slices.Sort(nums)
	return nums
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, format string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf(format, args...)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func expectOnDisk(t *testing.T, fileNums []uint64, why string) {
	t.Helper()
	for _, fn := range fileNums {
		if !sstOnDisk(fn) {
			t.Fatalf("file %d was deleted from disk although %s", fn, why)
		}
	}
}

func TestCleanerDeletesCompactedInputs(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType

	a := flushL0(t, s, &lsn, kv{key: "k1", val: "a"}, kv{key: "k3", val: "a"})
	b := flushL0(t, s, &lsn, kv{key: "k2", val: "b"}, kv{key: "k3", val: "b"})
	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a, b}, TargetFileSize: 1 << 30})

	waitUntil(t, cleanerTicks, func() bool { return !sstOnDisk(a) && !sstOnDisk(b) },
		"compacted input files %d, %d still on disk; disk=%v live=%v", a, b, diskFiles(t), liveFiles(s))
	expectOnDisk(t, liveFiles(s), "it is in the current version")

	expectGet(t, s, lsn, "k1", []byte("a"))
	expectGet(t, s, lsn, "k2", []byte("b"))
	expectGet(t, s, lsn, "k3", []byte("b"))
}

func TestCleanerDeletesOutputLevelInputs(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType

	a := flushL0(t, s, &lsn, kv{key: "k1", val: "a"}, kv{key: "k3", val: "a"})
	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a}, TargetFileSize: 1 << 30})
	l1 := levelFileNums(s, 1)

	c := flushL0(t, s, &lsn, kv{key: "k2", val: "c"}, kv{key: "k3", val: "c"})
	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{c}, OutputFileNums: l1, TargetFileSize: 1 << 30})

	stale := append([]uint64{a, c}, l1...)
	waitUntil(t, cleanerTicks, func() bool {
		return !slices.ContainsFunc(stale, sstOnDisk)
	}, "stale files %v not all deleted; disk=%v live=%v", stale, diskFiles(t), liveFiles(s))
	expectOnDisk(t, liveFiles(s), "it is in the current version")

	expectGet(t, s, lsn, "k1", []byte("a"))
	expectGet(t, s, lsn, "k3", []byte("c"))
}

func TestCleanerKeepsFilesOfHeldVersion(t *testing.T) {
	cases := []struct {
		name         string
		newerFlushes int
	}{
		{name: "held version is the one compacted from"},
		{name: "newer unheld versions in between", newerFlushes: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newManualStorage(t)
			var lsn constants.LsnType

			inputs := []uint64{
				flushL0(t, s, &lsn, kv{key: "k1", val: "a"}, kv{key: "k3", val: "a"}),
				flushL0(t, s, &lsn, kv{key: "k2", val: "b"}, kv{key: "k3", val: "b"}),
			}
			held := s.manifest.AcquireRef()
			released := false
			defer func() {
				if !released {
					s.manifest.ReleaseRef(held)
				}
			}()

			for i := range tc.newerFlushes {
				inputs = append(inputs, flushL0(t, s, &lsn, kv{key: fmt.Sprintf("k%d", 4+i), val: "n"}))
			}
			runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: inputs, TargetFileSize: 1 << 30})

			time.Sleep(cleanerTicks)
			var heldFiles []uint64
			for _, level := range held.Levels {
				for _, m := range level {
					heldFiles = append(heldFiles, m.SstFileNum)
				}
			}
			expectOnDisk(t, heldFiles, "a reader still holds a version that lists it")
			for _, fn := range heldFiles {
				if got := fileContents(t, s, fn); len(got) == 0 {
					t.Fatalf("file %d of the held version can no longer be read", fn)
				}
			}

			s.manifest.ReleaseRef(held)
			released = true
			waitUntil(t, cleanerTicks, func() bool {
				return !slices.ContainsFunc(inputs, sstOnDisk)
			}, "compacted files %v still on disk after the last reader released; disk=%v live=%v", inputs, diskFiles(t), liveFiles(s))
			expectOnDisk(t, liveFiles(s), "it is in the current version")
		})
	}
}

func TestCleanerLeavesOnlyLiveFiles(t *testing.T) {
	s := newTestStorage(t)

	seed := uint64(rand.Int64())
	t.Logf("seed=%d", seed)
	r := rand.New(rand.NewPCG(seed, seed))

	model := map[string][]byte{}
	var lsn constants.LsnType
	for i := range 30_000 {
		k := fmt.Sprintf("key-%05d", r.IntN(3000))
		if r.IntN(100) < 75 {
			v := fmt.Appendf(nil, "val-%d-%s", i, bytes.Repeat([]byte("x"), r.IntN(100)))
			lsn = put(s, []byte(k), v)
			model[k] = v
		} else {
			lsn = del(s, []byte(k))
			delete(model, k)
		}
	}
	waitIdle(t, s)

	waitUntil(t, 5*time.Second, func() bool { return slices.Equal(diskFiles(t), liveFiles(s)) },
		"data dir does not match the current version after settling\ndisk=%v\nlive=%v", diskFiles(t), liveFiles(s))

	for k, want := range model {
		expectGet(t, s, lsn, k, want)
	}
	got := scanAll(t, s, nil, nil, 97, lsn)
	want := expectedRange(model, nil, nil)
	if len(got) != len(want) {
		t.Fatalf("range returned %d entries, model has %d", len(got), len(want))
	}
}

// Readers run while writers keep triggering flushes, compactions and file deletion.
// Writers only rewrite the values the model already has, so every read has one right answer.
func TestReadersDuringCompactionAndCleanup(t *testing.T) {
	s := newTestStorage(t)

	const numKeys = 1500
	model := map[string][]byte{}
	// readers use the latest LSN at the time of each read, like a server request does
	var lastLsn atomic.Uint64
	for i := range numKeys {
		k := fmt.Sprintf("key-%05d", i)
		v := fmt.Appendf(nil, "val-%d-%s", i, bytes.Repeat([]byte("x"), i%150))
		lastLsn.Store(uint64(put(s, []byte(k), v)))
		model[k] = v
	}
	keys := make([]string, 0, numKeys)
	for k := range model {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var stop atomic.Bool
	var failed atomic.Bool
	var wg sync.WaitGroup
	report := func(format string, args ...any) {
		if failed.CompareAndSwap(false, true) {
			t.Errorf(format, args...)
		}
		stop.Store(true)
	}

	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(g), 7))
			for !stop.Load() {
				if r.IntN(4) > 0 {
					k := keys[r.IntN(len(keys))]
					got, err := s.Get([]byte(k))
					if err != nil {
						report("Get(%q) during compaction failed: %v", k, err)
						continue
					}
					if !bytes.Equal(got, model[k]) {
						report("Get(%q) during compaction = %.30q, want %.30q", k, got, model[k])
					}
					continue
				}
				i := r.IntN(len(keys))
				resp := s.Range([]byte(keys[i]), nil, 50)
				if resp.Err != nil {
					report("range from %q during compaction failed: %v", keys[i], resp.Err)
					continue
				}
				for j, d := range resp.Data {
					if i+j >= len(keys) {
						report("range from %q returned more keys than exist", keys[i])
						break
					}
					if string(d.Key) != keys[i+j] || !bytes.Equal(d.Value, model[keys[i+j]]) {
						report("range from %q item %d = %q, want %q", keys[i], j, d.Key, keys[i+j])
						break
					}
				}
			}
		}()
	}

	r := rand.New(rand.NewPCG(1, 2))
	for range 40_000 {
		if stop.Load() {
			break
		}
		k := keys[r.IntN(len(keys))]
		lastLsn.Store(uint64(put(s, []byte(k), model[k])))
	}
	waitIdle(t, s)
	stop.Store(true)
	wg.Wait()

	if !failed.Load() {
		waitUntil(t, 5*time.Second, func() bool { return slices.Equal(diskFiles(t), liveFiles(s)) },
			"data dir does not match the current version after settling\ndisk=%v\nlive=%v", diskFiles(t), liveFiles(s))
	}
}
