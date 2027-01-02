package storage

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/compaction"
	"github.com/ssg2526/shunyaDB/internal/memtable"
	"github.com/ssg2526/shunyaDB/internal/sstable"
)

type kv struct {
	key, val string
	del      bool
}

type fileEntry struct {
	key   constants.InternalKey
	value []byte
}

type nopPicker struct{}

func (nopPicker) Pick([][]sstable.SSTableMeta, []*compaction.Plan) *compaction.Plan { return nil }

// newManualStorage is a storage whose compactions only run when a test calls RunCompaction itself.
func newManualStorage(t *testing.T) *Storage {
	t.Helper()
	s := newTestStorage(t)
	s.picker = nopPicker{}
	return s
}

func flushL0(t *testing.T, s *Storage, lsn *constants.LsnType, entries ...kv) uint64 {
	t.Helper()
	// continue after anything already written through the public API
	*lsn = max(*lsn, constants.LsnType(s.visibleLsn.Load()))
	mem := memtable.NewMemtable(memtable.SKIPLIST)
	for _, e := range entries {
		*lsn++
		if e.del {
			mem.Put([]byte(e.key), nil, *lsn, constants.DelEntry)
		} else {
			mem.Put([]byte(e.key), []byte(e.val), *lsn, constants.PutEntry)
		}
	}
	s.FlushMemTable(mem)
	// make the flushed entries readable and keep later writes above them
	s.wal.AdvanceLsnTo(*lsn)
	s.visibleLsn.Store(uint64(*lsn))
	return atomic.LoadUint64(&s.manifest.maxSStFileNum)
}

func runCompaction(t *testing.T, s *Storage, plan *compaction.Plan) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("RunCompaction panicked: %v", r)
		}
	}()
	s.RunCompaction(plan)
}

func levelFiles(s *Storage, lvl int) []sstable.SSTableMeta {
	return s.manifest.currentVersion.Levels[lvl]
}

func levelFileNums(s *Storage, lvl int) []uint64 {
	var nums []uint64
	for _, m := range levelFiles(s, lvl) {
		nums = append(nums, m.SstFileNum)
	}
	return nums
}

func levelOf(s *Storage, fileNum uint64) int {
	for lvl, level := range s.manifest.currentVersion.Levels {
		for _, m := range level {
			if m.SstFileNum == fileNum {
				return lvl
			}
		}
	}
	return -1
}

func fileContents(t *testing.T, s *Storage, fileNum uint64) []fileEntry {
	t.Helper()
	it := sstable.NewIterator(s.ctx, fileNum, s.cacheManager, constants.Range)
	defer it.Close()
	var out []fileEntry
	for it.First(); it.Valid(); it.Next() {
		out = append(out, fileEntry{key: it.Key(), value: it.Value()})
	}
	return out
}

func expectGet(t *testing.T, s *Storage, lsn constants.LsnType, key string, want []byte) {
	t.Helper()
	got := get(t, s, []byte(key))
	if !bytes.Equal(got, want) {
		t.Fatalf("Get(%q) = %.30q, want %.30q", key, got, want)
	}
}

func TestValidatePlanOnFreshStorage(t *testing.T) {
	s := newManualStorage(t)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("ValidatePlan panicked with no compaction running: %v", r)
		}
	}()
	if !s.ValidatePlan(&compaction.Plan{InputFileNums: []uint64{1, 2}}) {
		t.Fatal("plan rejected although no compaction is running")
	}
}

func TestValidatePlanRejectsOverlap(t *testing.T) {
	s := newManualStorage(t)
	running := []*compaction.Plan{{InputFileNums: []uint64{1, 2}, OutputFileNums: []uint64{3}}}
	s.compactionQPtr.Store(&running)
	// the fake plan never finishes; clear it so the idle wait at cleanup doesn't wait on it
	defer func() {
		none := []*compaction.Plan{}
		s.compactionQPtr.Store(&none)
	}()

	if s.ValidatePlan(&compaction.Plan{InputFileNums: []uint64{2, 4}}) {
		t.Fatal("plan sharing input file 2 with a running compaction was accepted")
	}
	if s.ValidatePlan(&compaction.Plan{InputFileNums: []uint64{4}, OutputFileNums: []uint64{3}}) {
		t.Fatal("plan sharing output file 3 with a running compaction was accepted")
	}
	if !s.ValidatePlan(&compaction.Plan{InputFileNums: []uint64{4}, OutputFileNums: []uint64{5}}) {
		t.Fatal("plan with no shared files was rejected")
	}
}

func TestCompactionRemovesInputsFromEveryLevel(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType

	a := flushL0(t, s, &lsn, kv{key: "k1", val: "a"}, kv{key: "k3", val: "a"})
	b := flushL0(t, s, &lsn, kv{key: "k2", val: "b"}, kv{key: "k4", val: "b"})

	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a, b}, TargetFileSize: 1 << 30})

	for _, fn := range []uint64{a, b} {
		if lvl := levelOf(s, fn); lvl != -1 {
			t.Fatalf("L0->L1: input file %d still present in level %d", fn, lvl)
		}
	}
	l1 := levelFileNums(s, 1)
	if len(l1) == 0 {
		t.Fatal("L0->L1: no output file in level 1")
	}

	c := flushL0(t, s, &lsn, kv{key: "k2", val: "c"}, kv{key: "k5", val: "c"})
	inputs := append([]uint64{c}, l1...)
	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{c}, OutputFileNums: l1, TargetFileSize: 1 << 30})

	for _, fn := range inputs {
		if lvl := levelOf(s, fn); lvl != -1 {
			t.Fatalf("L0+L1->L1: input file %d still present in level %d", fn, lvl)
		}
	}
	if n := len(levelFiles(s, 0)); n != 0 {
		t.Fatalf("level 0 should be empty, has %d files", n)
	}

	expectGet(t, s, lsn, "k1", []byte("a"))
	expectGet(t, s, lsn, "k2", []byte("c"))
	expectGet(t, s, lsn, "k5", []byte("c"))
}

func TestCompactionKeepsOnlyNewestVersion(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType

	a := flushL0(t, s, &lsn, kv{key: "k1", val: "old"}, kv{key: "k2", val: "old"}, kv{key: "k3", val: "old"})
	b := flushL0(t, s, &lsn, kv{key: "k1", val: "new"}, kv{key: "k2", del: true})

	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a, b}, TargetFileSize: 1 << 30})

	var entries []fileEntry
	for _, fn := range levelFileNums(s, 1) {
		entries = append(entries, fileContents(t, s, fn)...)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if seen[string(e.key.Key)] {
			t.Fatalf("output holds more than one version of %q", e.key.Key)
		}
		seen[string(e.key.Key)] = true
	}
	if !seen["k2"] {
		t.Fatal("tombstone for k2 was dropped although DropTombstones is false")
	}

	expectGet(t, s, lsn, "k1", []byte("new"))
	expectGet(t, s, lsn, "k2", nil)
	expectGet(t, s, lsn, "k3", []byte("old"))
}

func TestCompactionDropTombstonesDoesNotResurrect(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType

	a := flushL0(t, s, &lsn, kv{key: "gone", val: "old"}, kv{key: "keep", val: "v"})
	b := flushL0(t, s, &lsn, kv{key: "gone", del: true})

	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a, b}, DropTombstones: true, TargetFileSize: 1 << 30})

	for _, fn := range levelFileNums(s, 1) {
		for _, e := range fileContents(t, s, fn) {
			if string(e.key.Key) == "gone" {
				t.Fatalf("output file %d still has an entry for deleted key: lsn=%d type=%v value=%q", fn, e.key.Lsn, e.key.EntryType, e.value)
			}
		}
	}
	expectGet(t, s, lsn, "gone", nil)
	expectGet(t, s, lsn, "keep", []byte("v"))
}

func TestCompactionAllEntriesDropped(t *testing.T) {
	t.Run("whole compaction", func(t *testing.T) {
		s := newManualStorage(t)
		var lsn constants.LsnType
		a := flushL0(t, s, &lsn, kv{key: "k1", del: true}, kv{key: "k2", del: true})

		runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a}, DropTombstones: true, TargetFileSize: 1 << 30})

		if lvl := levelOf(s, a); lvl != -1 {
			t.Fatalf("input file still present in level %d", lvl)
		}
		if n := len(levelFiles(s, 1)); n != 0 {
			t.Fatalf("expected no output files, level 1 has %d", n)
		}
	})

	t.Run("everything after a split", func(t *testing.T) {
		s := newManualStorage(t)
		var lsn constants.LsnType
		big := string(bytes.Repeat([]byte("x"), sstable.SSTABLE_BLOCK_SIZE_BYTES))
		a := flushL0(t, s, &lsn, kv{key: "k1", val: big}, kv{key: "k2", del: true}, kv{key: "k3", del: true})

		runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a}, DropTombstones: true, TargetFileSize: 1})

		expectGet(t, s, lsn, "k1", []byte(big))
		expectGet(t, s, lsn, "k2", nil)
	})
}

func TestCompactionSplitsIntoOrderedFiles(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType
	model := map[string][]byte{}

	// random values, so that compression can't shrink the output below TargetFileSize
	r := rand.New(rand.NewPCG(1, 2))
	var inputs []uint64
	for round := range 3 {
		var entries []kv
		for i := range 400 {
			k := fmt.Sprintf("key-%05d", (i*7+round*13)%600)
			random := make([]byte, 150)
			for j := range random {
				random[j] = byte(r.Uint32())
			}
			v := fmt.Sprintf("r%d-%s", round, random)
			entries = append(entries, kv{key: k, val: v})
			model[k] = []byte(v)
		}
		inputs = append(inputs, flushL0(t, s, &lsn, entries...))
	}

	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: inputs, TargetFileSize: 4 * sstable.SSTABLE_BLOCK_SIZE_BYTES})

	l1 := levelFiles(s, 1)
	if len(l1) < 2 {
		t.Fatalf("expected the output to be split into several files, got %d", len(l1))
	}
	for i, m := range l1 {
		if bytes.Compare(m.MinKey, m.MaxKey) > 0 {
			t.Fatalf("file %d: minKey %q > maxKey %q", m.SstFileNum, m.MinKey, m.MaxKey)
		}
		if i > 0 && bytes.Compare(l1[i-1].MaxKey, m.MinKey) >= 0 {
			t.Fatalf("L1 files overlap: file %d maxKey %q >= file %d minKey %q", l1[i-1].SstFileNum, l1[i-1].MaxKey, m.SstFileNum, m.MinKey)
		}
	}

	for k, v := range model {
		expectGet(t, s, lsn, k, v)
	}
}

func TestCompactionReleasesInputFiles(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType

	a := flushL0(t, s, &lsn, kv{key: "k1", val: "a"})
	b := flushL0(t, s, &lsn, kv{key: "k2", val: "b"})

	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a, b}, TargetFileSize: 1 << 30})

	for _, fn := range []uint64{a, b} {
		sstRead, ok := s.cacheManager.OpenSstCache.GetIfPresent(fn)
		if !ok {
			continue
		}
		if refs := sstRead.RefCounter.Load(); refs != 1 {
			t.Fatalf("input file %d still has %d references after compaction, want 1", fn, refs)
		}
	}
}

func TestCompactionAgainstModel(t *testing.T) {
	s := newManualStorage(t)
	seed := uint64(rand.Int64())
	t.Logf("seed=%d", seed)
	r := rand.New(rand.NewPCG(seed, seed))

	var lsn constants.LsnType
	model := map[string][]byte{}
	const numKeys = 1000
	key := func(i int) string { return fmt.Sprintf("key-%05d", i) }

	for round := range 12 {
		var entries []kv
		seen := map[string]bool{}
		for i := range 300 {
			k := key(r.IntN(numKeys))
			if seen[k] {
				continue
			}
			seen[k] = true
			if r.IntN(100) < 25 {
				entries = append(entries, kv{key: k, del: true})
				delete(model, k)
			} else {
				v := fmt.Sprintf("v-%d-%d-%s", round, i, bytes.Repeat([]byte("x"), r.IntN(150)))
				entries = append(entries, kv{key: k, val: v})
				model[k] = []byte(v)
			}
		}
		flushL0(t, s, &lsn, entries...)

		if round%3 != 2 {
			continue
		}

		runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: levelFileNums(s, 0), OutputFileNums: levelFileNums(s, 1), DropTombstones: true, TargetFileSize: 8 * sstable.SSTABLE_BLOCK_SIZE_BYTES})

		for i := range numKeys {
			k := key(i)
			got := get(t, s, []byte(k))
			if want := model[k]; !bytes.Equal(got, want) {
				t.Fatalf("round %d: Get(%q) = %.30q, want %.30q (seed=%d)", round, k, got, want, seed)
			}
		}

		got := scanAll(t, s, []byte(key(0)), nil, 50, lsn)
		want := expectedRange(model, []byte(key(0)), nil)
		if len(got) != len(want) {
			t.Fatalf("round %d: range returned %d items, want %d (seed=%d)", round, len(got), len(want), seed)
		}
		for j := range want {
			if !bytes.Equal(got[j].Value, want[j]) {
				t.Fatalf("round %d: range item %d = %.30q, want %.30q (seed=%d)", round, j, got[j].Value, want[j], seed)
			}
		}
	}
}

func TestFileSizeMatchesDisk(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType

	var entries []kv
	for i := range 300 {
		entries = append(entries, kv{key: fmt.Sprintf("key-%05d", i), val: string(bytes.Repeat([]byte("v"), 60))})
	}
	a := flushL0(t, s, &lsn, entries...)
	b := flushL0(t, s, &lsn, entries[:100]...)
	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a, b}, TargetFileSize: 4 * sstable.SSTABLE_BLOCK_SIZE_BYTES})
	flushL0(t, s, &lsn, entries[200:]...)

	checkSizes := func(when string, levels [][]sstable.SSTableMeta) {
		t.Helper()
		for lvl, level := range levels {
			for _, m := range level {
				info, err := os.Stat(filepath.Join(config.ShunyaConfigs.DataDir, fmt.Sprintf("%016d.sst", m.SstFileNum)))
				if err != nil {
					t.Fatalf("%s: stat file %d: %v", when, m.SstFileNum, err)
				}
				if int64(m.SstSize) != info.Size() {
					t.Fatalf("%s: L%d file %d has stored size %d, actual size %d", when, lvl, m.SstFileNum, m.SstSize, info.Size())
				}
			}
		}
	}
	checkSizes("live version", s.manifest.currentVersion.Levels)

	live := liveFiles(s)
	replayed, err := InitManifest()
	if err != nil {
		t.Fatal(err)
	}
	var replayedFiles []uint64
	for _, level := range replayed.currentVersion.Levels {
		for _, m := range level {
			replayedFiles = append(replayedFiles, m.SstFileNum)
		}
	}
	slices.Sort(replayedFiles)
	if !slices.Equal(replayedFiles, live) {
		t.Fatalf("manifest replay rebuilt files %v, live version has %v", replayedFiles, live)
	}
	checkSizes("after manifest replay", replayed.currentVersion.Levels)
}

func TestCompactionEndToEnd(t *testing.T) {
	s := newTestStorage(t)

	seed := uint64(rand.Int64())
	t.Logf("seed=%d", seed)
	r := rand.New(rand.NewPCG(seed, seed))

	model := map[string][]byte{}
	const numKeys = 3000
	var lastLsn constants.LsnType
	key := func(i int) []byte { return fmt.Appendf(nil, "key-%05d", i) }

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 60_000 {
			k := key(r.IntN(numKeys))
			if r.IntN(100) < 20 {
				lastLsn = del(s, k)
				delete(model, string(k))
			} else {
				v := fmt.Appendf(nil, "v-%d-%s", i, bytes.Repeat([]byte("x"), r.IntN(150)))
				lastLsn = put(s, k, v)
				model[string(k)] = v
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatalf("writes stalled: flushed memtables waiting = %d, running compactions = %d", len(*s.mtQPtr.Load())-1, len(*s.compactionQPtr.Load()))
	}

	waitIdle(t, s)

	version := s.manifest.AcquireRef()
	defer s.manifest.ReleaseRef(version)
	compacted := false
	for lvl, level := range version.Levels {
		if lvl == 0 {
			continue
		}
		if len(level) > 0 {
			compacted = true
		}
		sorted := slices.Clone(level)
		slices.SortFunc(sorted, func(a, b sstable.SSTableMeta) int { return bytes.Compare(a.MinKey, b.MinKey) })
		for i := 1; i < len(sorted); i++ {
			if bytes.Compare(sorted[i-1].MaxKey, sorted[i].MinKey) >= 0 {
				t.Fatalf("L%d files %d [%s,%s] and %d [%s,%s] overlap", lvl, sorted[i-1].SstFileNum, sorted[i-1].MinKey, sorted[i-1].MaxKey, sorted[i].SstFileNum, sorted[i].MinKey, sorted[i].MaxKey)
			}
		}
	}
	if !compacted {
		t.Fatal("no compaction ran: every file is still in L0")
	}

	for i := range numKeys {
		k := key(i)
		if got, want := get(t, s, k), model[string(k)]; !bytes.Equal(got, want) {
			t.Fatalf("Get(%s) = %.30q, want %.30q (seed=%d)", k, got, want, seed)
		}
	}
	got := scanAll(t, s, key(0), nil, 100, lastLsn)
	want := expectedRange(model, key(0), nil)
	if len(got) != len(want) {
		t.Fatalf("range returned %d items, want %d (seed=%d)", len(got), len(want), seed)
	}
	for j := range want {
		if !bytes.Equal(got[j].Value, want[j]) {
			t.Fatalf("range item %d = %.30q, want %.30q (seed=%d)", j, got[j].Value, want[j], seed)
		}
	}
}
