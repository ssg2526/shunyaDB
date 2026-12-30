package storage

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ssg2526/shunyaDB/config"
	"github.com/ssg2526/shunyaDB/internal/compaction"
	"github.com/ssg2526/shunyaDB/internal/constants"
	"github.com/ssg2526/shunyaDB/internal/memtable"
	"github.com/ssg2526/shunyaDB/internal/sstable"
)

var errDisk = errors.New("no space left on device")

// faultyFile fails manifest I/O on demand.
type faultyFile struct {
	logFile
	failWrite    atomic.Bool // writes half of the data, then fails
	failSync     atomic.Int32
	failTruncate atomic.Bool
	failures     atomic.Int32 // failed writes and syncs
}

func (f *faultyFile) Write(p []byte) (int, error) {
	if f.failWrite.Load() {
		f.failures.Add(1)
		n, _ := f.logFile.Write(p[:len(p)/2])
		return n, errDisk
	}
	return f.logFile.Write(p)
}

func (f *faultyFile) Sync() error {
	if f.failSync.Load() > 0 {
		f.failSync.Add(-1)
		f.failures.Add(1)
		return errDisk
	}
	return f.logFile.Sync()
}

func (f *faultyFile) Truncate(size int64) error {
	if f.failTruncate.Load() {
		return errDisk
	}
	return f.logFile.Truncate(size)
}

func injectFaults(s *Storage) *faultyFile {
	s.manifest.appendMu.Lock()
	defer s.manifest.appendMu.Unlock()
	f := &faultyFile{logFile: s.manifest.manifestFile}
	s.manifest.manifestFile = f
	s.manifest.bufWriter.Reset(f)
	return f
}

func manifestSize(t *testing.T, s *Storage) int64 {
	t.Helper()
	info, err := s.manifest.manifestFile.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func durableLsn(s *Storage) constants.LsnType {
	s.manifest.appendMu.Lock()
	defer s.manifest.appendMu.Unlock()
	return s.manifest.maxLsn
}

func memtableWith(key, val string, lsn constants.LsnType) memtable.Memtable {
	mem := memtable.NewMemtable(memtable.SKIPLIST)
	mem.Put([]byte(key), []byte(val), lsn, constants.PutEntry)
	return mem
}

// A failed manifest append must change nothing: not the flushed LSN, not the
// file, not the live version, and it must not poison later appends.
func TestFailedManifestAppendIsRolledBack(t *testing.T) {
	cases := []struct {
		name  string
		fail  func(f *faultyFile)
		clear func(f *faultyFile)
	}{
		{name: "partial write", fail: func(f *faultyFile) { f.failWrite.Store(true) }, clear: func(f *faultyFile) { f.failWrite.Store(false) }},
		{name: "sync", fail: func(f *faultyFile) { f.failSync.Store(1) }, clear: func(*faultyFile) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newManualStorage(t)
			var lsn constants.LsnType
			flushL0(t, s, &lsn, kv{key: "a", val: "1"})
			before := lsn
			size, live, disk := manifestSize(t, s), liveFiles(s), diskFiles(t)
			f := injectFaults(s)

			mem := memtableWith("b", "2", before+1)
			queue := append(slices.Clone(*s.mtQPtr.Load()), mem)
			s.mtQPtr.Store(&queue)
			s.visibleLsn.Store(uint64(before + 1))

			tc.fail(f)
			if err := s.FlushMemTable(mem); !errors.Is(err, errDisk) {
				t.Fatalf("FlushMemTable = %v, want %v", err, errDisk)
			}
			if got := durableLsn(s); got != before {
				t.Fatalf("flushed LSN moved to %d after a failed append, want %d", got, before)
			}
			if got := manifestSize(t, s); got != size {
				t.Fatalf("manifest is %d bytes, want %d", got, size)
			}
			if !slices.Equal(liveFiles(s), live) || !slices.Equal(diskFiles(t), disk) {
				t.Fatalf("live = %v disk = %v, want %v and %v", liveFiles(s), diskFiles(t), live, disk)
			}
			expectGet(t, s, before+1, "b", []byte("2")) // still served from memory

			tc.clear(f)
			if err := s.FlushMemTable(mem); err != nil {
				t.Fatalf("retry: %v", err)
			}
			if slices.Contains(*s.mtQPtr.Load(), mem) {
				t.Fatal("memtable still in memory after a successful retry")
			}
			replayed, err := InitManifest()
			if err != nil {
				t.Fatal(err)
			}
			if replayed.maxLsn != before+1 {
				t.Fatalf("replayed flushed LSN = %d, want %d", replayed.maxLsn, before+1)
			}
			s.visibleLsn.Store(uint64(before + 1))
			expectGet(t, s, before+1, "a", []byte("1"))
			expectGet(t, s, before+1, "b", []byte("2"))
		})
	}
}

// If the partial record cannot be removed, nothing more may be appended after
// it, and the SST it may name has to stay.
func TestManifestIsUnusableIfRollbackFails(t *testing.T) {
	s := newManualStorage(t)
	f := injectFaults(s)
	f.failSync.Store(1)
	f.failTruncate.Store(true)

	mem := memtableWith("k", "v", 1)
	if err := s.FlushMemTable(mem); !errors.Is(err, errManifestBroken) {
		t.Fatalf("FlushMemTable = %v, want %v", err, errManifestBroken)
	}
	if n := len(diskFiles(t)); n != 1 {
		t.Fatalf("%d SSTs on disk, want the one the record may name", n)
	}
	size := manifestSize(t, s)
	f.failTruncate.Store(false)
	if err := s.FlushMemTable(mem); !errors.Is(err, errManifestBroken) {
		t.Fatalf("second FlushMemTable = %v, want %v", err, errManifestBroken)
	}
	if got := manifestSize(t, s); got != size {
		t.Fatalf("appended to a broken manifest: %d -> %d bytes", size, got)
	}
	if got := durableLsn(s); got != 0 {
		t.Fatalf("flushed LSN = %d, want 0", got)
	}
}

func TestFlushKeepsMemtableWhenSstCannotBeCreated(t *testing.T) {
	s := newManualStorage(t)
	dataDir := config.ShunyaConfigs.DataDir
	config.ShunyaConfigs.DataDir = dataDir + "/missing"
	defer func() { config.ShunyaConfigs.DataDir = dataDir }()

	mem := memtableWith("k", "v", 1)
	queue := append(slices.Clone(*s.mtQPtr.Load()), mem)
	s.mtQPtr.Store(&queue)

	if err := s.FlushMemTable(mem); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("FlushMemTable = %v, want %v", err, os.ErrNotExist)
	}
	if !slices.Contains(*s.mtQPtr.Load(), mem) || len(liveFiles(s)) != 0 || durableLsn(s) != 0 {
		t.Fatalf("failed flush changed state: live=%v flushed=%d", liveFiles(s), durableLsn(s))
	}
	// leave only the active memtable, so the idle wait at cleanup can finish
	queue = queue[:len(queue)-1]
	s.mtQPtr.Store(&queue)
}

// The flush loop retries the failing memtable and flushes nothing newer first.
// Once the disk recovers, everything is flushed and survives a restart.
func TestFlushLoopRetriesInOrder(t *testing.T) {
	s := newTestStorageWith(t, func(c *config.ShunyaDBConfig) {
		c.MemTableFlushSizeByte = 1024
		c.FlushQueueSize = 16
	})
	f := injectFaults(s)
	f.failWrite.Store(true)

	const keys = 100
	val := bytes.Repeat([]byte("v"), 100)
	for i := range keys {
		put(s, fmt.Appendf(nil, "k%03d", i), val)
	}
	if n := len(*s.mtQPtr.Load()); n < 3 {
		t.Fatalf("test needs several frozen memtables, got %d", n)
	}
	waitUntil(t, 5*time.Second, func() bool { return f.failures.Load() >= 3 }, "flush was not retried")
	if got := durableLsn(s); got != 0 {
		t.Fatalf("flushed LSN = %d while every flush fails", got)
	}
	s.manifest.appendMu.Lock()
	l0 := len(s.manifest.currentVersion.Levels[0])
	s.manifest.appendMu.Unlock()
	if l0 != 0 {
		t.Fatalf("%d files recorded while every append fails", l0)
	}

	f.failWrite.Store(false)
	waitIdle(t, s)
	s = reopen(t, s)
	for i := range keys {
		if got := get(t, s, fmt.Appendf(nil, "k%03d", i)); !bytes.Equal(got, val) {
			t.Fatalf("k%03d = %.20q after recovery", i, got)
		}
	}
}

func TestCloseWhileFlushKeepsFailing(t *testing.T) {
	s := newTestStorageWith(t, func(c *config.ShunyaDBConfig) {
		c.MemTableFlushSizeByte = 1024
		c.FlushQueueSize = 16
	})
	f := injectFaults(s)
	f.failWrite.Store(true)
	for i := range 50 {
		put(s, fmt.Appendf(nil, "k%03d", i), bytes.Repeat([]byte("v"), 100))
	}
	waitUntil(t, 5*time.Second, func() bool { return f.failures.Load() > 0 }, "no flush was attempted")

	s = reopen(t, s) // the writes come back from the WAL
	for i := range 50 {
		if got := get(t, s, fmt.Appendf(nil, "k%03d", i)); len(got) != 100 {
			t.Fatalf("k%03d lost: %q", i, got)
		}
	}
}

// A compaction that fails part way leaves its inputs live and no new files.
func TestFailedCompactionLeavesNoTrace(t *testing.T) {
	cases := []struct {
		name string
		fail func(t *testing.T, s *Storage)
	}{
		{name: "second output cannot be created", fail: func(t *testing.T, s *Storage) {
			// a file is already there under the number the second output will get
			taken := atomic.LoadUint64(&s.manifest.maxSStFileNum) + 2
			if err := os.WriteFile(filepath.Join(config.ShunyaConfigs.DataDir, fmt.Sprintf("%016d.sst", taken)), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { sstable.Remove(taken) })
		}},
		{name: "manifest append", fail: func(t *testing.T, s *Storage) { injectFaults(s).failSync.Store(1) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newManualStorage(t)
			var lsn constants.LsnType
			// block-sized values, so that each key goes to its own output file
			big := string(bytes.Repeat([]byte("v"), sstable.SSTABLE_BLOCK_SIZE_BYTES))
			a := flushL0(t, s, &lsn, kv{key: "k1", val: big}, kv{key: "k2", val: big})
			b := flushL0(t, s, &lsn, kv{key: "k3", val: big})
			live, size := liveFiles(s), manifestSize(t, s)
			tc.fail(t, s)
			disk := diskFiles(t)

			plan := &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a, b}, TargetFileSize: 1}
			if err := s.RunCompaction(plan); err == nil {
				t.Fatal("RunCompaction succeeded")
			}
			if !slices.Equal(liveFiles(s), live) || !slices.Equal(diskFiles(t), disk) {
				t.Fatalf("live = %v disk = %v, want %v and %v", liveFiles(s), diskFiles(t), live, disk)
			}
			if got := manifestSize(t, s); got != size {
				t.Fatalf("manifest is %d bytes, want %d", got, size)
			}
			expectGet(t, s, lsn, "k1", []byte(big))
			expectGet(t, s, lsn, "k3", []byte(big))
		})
	}
}

type fixedPicker struct{ plan compaction.Plan }

func (p fixedPicker) Pick([][]sstable.SSTableMeta, []*compaction.Plan) *compaction.Plan {
	plan := p.plan
	return &plan
}

// The picker would choose a failed compaction again at once. The compaction loop
// must not spin on it while the disk is failing.
func TestCompactionLoopDoesNotSpinOnFailure(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType
	a := flushL0(t, s, &lsn, kv{key: "k", val: "v"})
	plan := compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a}, TargetFileSize: 1 << 30}
	s.picker = fixedPicker{plan}
	f := injectFaults(s)
	f.failWrite.Store(true)

	s.compactionQueue <- &plan
	waitUntil(t, time.Second, func() bool { return f.failures.Load() > 0 }, "compaction did not run")
	time.Sleep(100 * time.Millisecond)
	if n := f.failures.Load(); n != 1 {
		t.Fatalf("failed compaction was attempted %d times", n)
	}
}
