package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ssg2526/shunyaDB/config"
	"github.com/ssg2526/shunyaDB/internal/compaction"
	"github.com/ssg2526/shunyaDB/internal/constants"
)

func sstPath(fileNum uint64) string {
	return filepath.Join(config.ShunyaConfigs.DataDir, fmt.Sprintf("%016d.sst", fileNum))
}

// blockRemoval makes os.Remove fail for an SST, even when run as root, by
// putting a non-empty directory where the file was.
func blockRemoval(t *testing.T, fileNum uint64) {
	t.Helper()
	if err := os.Remove(sstPath(fileNum)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sstPath(fileNum), "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func unblockRemoval(t *testing.T, fileNum uint64) {
	t.Helper()
	if err := os.Remove(filepath.Join(sstPath(fileNum), "blocker")); err != nil {
		t.Fatal(err)
	}
}

// compactTwo flushes two L0 files and compacts them away, leaving one superseded
// version whose stale files are those two.
func compactTwo(t *testing.T, s *Storage, lsn *constants.LsnType, outputs []uint64) (a, b uint64) {
	t.Helper()
	a = flushL0(t, s, lsn, kv{key: "k1", val: "a"})
	b = flushL0(t, s, lsn, kv{key: "k2", val: "b"})
	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a, b}, OutputFileNums: outputs, TargetFileSize: 1 << 30})
	return a, b
}

// Files that cannot be deleted must be retried later. They must not hang the
// cleaner, or make it forget other files.
func TestCleanerRetriesFailedRemovals(t *testing.T) {
	cases := []struct {
		name     string
		versions int // superseded versions with failing files
		failing  int // failing files in each, out of two
	}{
		{name: "one file of a version", versions: 1, failing: 1},
		{name: "both files of a version", versions: 1, failing: 2},
		{name: "one file in each of two versions", versions: 2, failing: 1},
		{name: "every file in several versions", versions: 3, failing: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newManualStorage(t)
			var lsn constants.LsnType

			// keep the cleaner away until the failures are set up
			held := s.manifest.AcquireRef()
			var blocked, removable []uint64
			for range tc.versions {
				a, b := compactTwo(t, s, &lsn, levelFileNums(s, 1))
				for i, fn := range []uint64{a, b} {
					if i < tc.failing {
						blockRemoval(t, fn)
						blocked = append(blocked, fn)
					} else {
						removable = append(removable, fn)
					}
				}
			}
			s.manifest.ReleaseRef(held)

			// several ticks, each of which fails on the blocked files again
			time.Sleep(cleanerTicks)
			for _, fn := range removable {
				if sstOnDisk(fn) {
					t.Fatalf("file %d was not deleted although nothing blocks it", fn)
				}
			}

			for _, fn := range blocked {
				unblockRemoval(t, fn)
			}
			waitUntil(t, 2*time.Second, func() bool {
				for _, fn := range blocked {
					if sstOnDisk(fn) {
						return false
					}
				}
				return true
			}, "files %v were never deleted after removal started working", blocked)

			within(t, 10*time.Second, "Close", s.Close)
		})
	}
}

// A file that is already gone needs no retry.
func TestCleanerTreatsMissingFileAsDeleted(t *testing.T) {
	s := newManualStorage(t)
	s.compactionCleanTicker.Stop()
	var lsn constants.LsnType

	a, b := compactTwo(t, s, &lsn, nil)
	if err := os.Remove(sstPath(a)); err != nil {
		t.Fatal(err)
	}
	// let a tick that was already pending finish before driving the cleaner here
	time.Sleep(cleanerTicks)
	s.cleanStaleVersions()

	if sstOnDisk(b) {
		t.Fatalf("file %d was not deleted", b)
	}
	if s.manifest.versionHead.Next != s.manifest.currentVersion {
		t.Fatal("a version with nothing left to delete is still in the list")
	}
}
