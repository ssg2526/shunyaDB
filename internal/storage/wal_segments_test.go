package storage

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/common"
)

// walSegments returns the start LSN of every WAL segment on disk, in order.
func walSegments(t *testing.T) []uint64 {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(config.ShunyaConfigs.WALDir, "wal-*.log"))
	if err != nil {
		t.Fatal(err)
	}
	var starts []uint64
	for _, p := range paths {
		n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "wal-"), ".log"), 10, 64)
		if err != nil {
			t.Fatalf("unexpected file %s in WAL dir", p)
		}
		starts = append(starts, n)
	}
	slices.Sort(starts)
	return starts
}

func flushedLsn(s *Storage) constants.LsnType {
	s.manifest.appendMu.Lock()
	defer s.manifest.appendMu.Unlock()
	return s.manifest.maxLsn
}

// Segments whose records are all flushed get deleted, and nothing a crash
// recovery would still need is lost: replaying the WAL from the flushed LSN
// must still return every write after it.
func TestWalSegmentsDeletedAfterFlush(t *testing.T) {
	s := newTestStorageWith(t, func(c *config.ShunyaDBConfig) {
		c.WALMaxSegmentSize = 4 << 10 // a few dozen writes per segment
		c.WALBufSyncIntervalMillis = 5
	})

	value := make([]byte, 100)
	for i := range 5000 { // more than one memtable, so some writes stay unflushed
		put(s, fmt.Appendf(nil, "key-%06d", i), value)
	}
	waitIdle(t, s)
	last := constants.LsnType(s.visibleLsn.Load())
	flushed := flushedLsn(s)
	if flushed == 0 || flushed >= last {
		t.Fatalf("test setup: flushed LSN %d, last LSN %d; want some flushed and some not", flushed, last)
	}

	// every segment except the newest is deletable once the next one starts below the flushed LSN
	waitUntil(t, 2*time.Second, func() bool {
		segs := walSegments(t)
		for i := 0; i+1 < len(segs); i++ {
			if segs[i+1] < uint64(flushed) {
				return false
			}
		}
		return true
	}, "flushed segments were not deleted: flushed LSN %d, segments %v", flushed, walSegments(t))

	if len(walSegments(t)) == 0 {
		t.Fatal("every WAL segment was deleted; the newest one must stay")
	}

	// with fsync off the newest records sit in the WAL's buffer until the background
	// flusher writes them to the file; give it a few intervals
	time.Sleep(50 * time.Millisecond)

	var replayed []constants.LsnType
	if err := s.wal.ReplayWal(flushed, func(lsn constants.LsnType, _ []byte) error {
		replayed = append(replayed, lsn)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if want := int(last - flushed); len(replayed) != want || (len(replayed) > 0 && (replayed[0] != flushed+1 || replayed[len(replayed)-1] != last)) {
		first, end := constants.LsnType(0), constants.LsnType(0)
		if len(replayed) > 0 {
			first, end = replayed[0], replayed[len(replayed)-1]
		}
		t.Fatalf("WAL replay after LSN %d returned %d records (%d..%d), want %d (%d..%d): unflushed writes were deleted",
			flushed, len(replayed), first, end, want, flushed+1, last)
	}
}
