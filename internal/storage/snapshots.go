package storage

import (
	"sync"

	constants "github.com/ssg2526/shunyaDB/internal/constants"
)

// snapshotTracker records the LSNs that reads in progress are reading at, so
// compaction keeps the versions they can still see.
type snapshotTracker struct {
	mu     sync.Mutex
	active map[constants.LsnType]int // LSN -> number of reads using it
}

// acquireSnapshot returns the LSN a new read sees. Pass it to releaseSnapshot
// when the read is done.
func (storage *Storage) acquireSnapshot() constants.LsnType {
	tracker := &storage.snapshots
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	// loaded under the lock, so oldestSnapshot can never miss a reader that is
	// older than the LSN it returns
	lsn := constants.LsnType(storage.visibleLsn.Load())
	if tracker.active == nil {
		tracker.active = make(map[constants.LsnType]int)
	}
	tracker.active[lsn]++
	return lsn
}

func (storage *Storage) releaseSnapshot(lsn constants.LsnType) {
	tracker := &storage.snapshots
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.active[lsn]--
	if tracker.active[lsn] == 0 {
		delete(tracker.active, lsn)
	}
}

// oldestSnapshot returns an LSN that no current or future read is older than.
func (storage *Storage) oldestSnapshot() constants.LsnType {
	tracker := &storage.snapshots
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	oldest := constants.LsnType(storage.visibleLsn.Load())
	for lsn := range tracker.active {
		oldest = min(oldest, lsn)
	}
	return oldest
}
