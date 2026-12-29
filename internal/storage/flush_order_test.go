package storage

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ssg2526/shunyaDB/internal/constants"
	"github.com/ssg2526/shunyaDB/internal/memtable"
)

// newRotationStorage is a storage with no background goroutines, so the test
// itself takes memtables off the flush queue and sees the order they arrive in.
func newRotationStorage(t *testing.T, queueSize, flushSize int) *Storage {
	t.Helper()
	testConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &Storage{
		activeMem:         memtable.NewMemtable(memtable.SKIPLIST),
		flushQueue:        make(chan memtable.Memtable, queueSize),
		memtableFlushSize: flushSize,
		ctx:               ctx,
		cancel:            cancel,
	}
	initial := []memtable.Memtable{s.activeMem}
	s.mtQPtr.Store(&initial)
	return s
}

// lsnBounds returns the lowest and highest LSN held by a memtable.
func lsnBounds(m memtable.Memtable) (lo, hi constants.LsnType) {
	it := m.NewRawIterator()
	for it.First(); it.Valid(); it.Next() {
		lsn := it.Key().Lsn
		if lo == 0 || lsn < lo {
			lo = lsn
		}
		hi = max(hi, lsn)
	}
	return lo, hi
}

func dropMemtable(s *Storage, flushed memtable.Memtable) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := slices.DeleteFunc(slices.Clone(*s.mtQPtr.Load()), func(m memtable.Memtable) bool { return m == flushed })
	s.mtQPtr.Store(&kept)
}

// Writers and the idle flush worker both freeze memtables. Whichever does, an
// older memtable must reach the flush queue before a newer one.
func TestMemtablesAreQueuedInFreezeOrder(t *testing.T) {
	s := newRotationStorage(t, 1, 64)
	s.idleFlushTicker = time.NewTicker(time.Microsecond)

	const writes = 20_000
	var wg sync.WaitGroup
	wg.Go(func() { s.StartIdleFlushWorker(0) })
	written := make(chan struct{})
	wg.Go(func() {
		defer close(written)
		for i := 1; i <= writes; i++ {
			s.applyToMemtable(constants.PutEntry, fmt.Appendf(nil, "k%08d", i), []byte("v"), constants.LsnType(i))
		}
	})
	defer wg.Wait()
	defer s.cancel()

	var lastHi constants.LsnType
	check := func(m memtable.Memtable) {
		lo, hi := lsnBounds(m)
		if lo <= lastHi {
			t.Fatalf("memtable with LSNs %d-%d was queued after one ending at LSN %d", lo, hi, lastHi)
		}
		lastHi = hi
		dropMemtable(s, m) // as a flush would, so the list of memtables stays short
	}
	for {
		select {
		case m := <-s.flushQueue:
			check(m)
		case <-written:
			for {
				select {
				case m := <-s.flushQueue:
					check(m)
				case <-time.After(100 * time.Millisecond):
					return
				}
			}
		}
	}
}

// While one frozen memtable is waiting for room in the flush queue, the next one
// must not be frozen and race it there.
func TestRotationWaitsForEarlierEnqueue(t *testing.T) {
	s := newRotationStorage(t, 1, 1<<20)
	s.flushQueue <- memtable.NewMemtable(memtable.SKIPLIST) // queue is now full

	always := func(memtable.Memtable) bool { return true }
	queued := func() int { return len(*s.mtQPtr.Load()) }

	var wg sync.WaitGroup
	wg.Go(func() { s.rotateMemTableIf(always) })
	waitUntil(t, time.Second, func() bool { return queued() == 2 }, "first rotation did not freeze")
	wg.Go(func() { s.rotateMemTableIf(always) })

	time.Sleep(50 * time.Millisecond)
	if n := queued(); n != 2 {
		t.Fatalf("second memtable was frozen before the first was queued: %d memtables", n)
	}
	// mu must stay free meanwhile, or the flush loop could never drain the queue
	if !s.mu.TryLock() {
		t.Fatal("storage.mu is held while waiting for the flush queue")
	}
	s.mu.Unlock()

	// shutdown releases both, and the second does not freeze anything
	s.cancel()
	within(t, time.Second, "rotations after cancel", wg.Wait)
	if n := queued(); n != 2 {
		t.Fatalf("a memtable was frozen after shutdown started: %d memtables", n)
	}
}
