package storage

import (
	"errors"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	contsants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/memtable"
	"github.com/ssg2526/shunyaDB/internal/sstable"
)

const (
	flushRetryMinDelay = 100 * time.Millisecond
	flushRetryMaxDelay = 10 * time.Second
)

func (storage *Storage) StartFlushLoop() {
	for {
		select {
		case <-storage.ctx.Done():
			return
		case memtable := <-storage.flushQueue:
			slog.Info("Flushing mem")
			if !storage.flushUntilDone(memtable) {
				return
			}
		}
	}
}

// flushUntilDone retries a failing flush with backoff. No later memtable may be
// flushed before this one, or the manifest's flushed LSN would pass writes that
// exist only in the WAL. So while it fails, the queue fills and writes block. It
// reports false if shutdown started first, leaving the memtable to WAL replay.
func (storage *Storage) flushUntilDone(memTable memtable.Memtable) bool {
	delay := flushRetryMinDelay
	for {
		err := storage.FlushMemTable(memTable)
		if err == nil {
			return true
		}
		slog.Error("memtable flush failed, will retry", "err", err, "retryIn", delay)
		select {
		case <-storage.ctx.Done():
			return false
		case <-time.After(delay):
		}
		delay = min(2*delay, flushRetryMaxDelay)
	}
}

func (storage *Storage) StartIdleFlushWorker(maxLifetime time.Duration) {
	for {
		select {
		case <-storage.idleFlushTicker.C:
			storage.mu.Lock()
			if storage.activeMem.Size() > 0 && time.Since(storage.activeMem.GetCreationTime()) >= maxLifetime {
				storage.activeMem.Freeze()
				memToflush := storage.activeMem
				storage.activeMem = storage.addMemTable()
				storage.mu.Unlock()
				select {
				case <-storage.ctx.Done():
					return
				case storage.flushQueue <- memToflush:
				}

				continue
			}
			storage.mu.Unlock()

		case <-storage.ctx.Done():
			return
		}
	}
}

// writeMemtable writes a memtable to a new SST. On error no file is left behind.
func writeMemtable(memTable memtable.Memtable, fileNum uint64) (*sstable.SSTable, error) {
	sst, err := sstable.OpenSSTable(fileNum)
	if err != nil {
		return nil, err
	}

	it := memTable.NewRawIterator()
	for it.First(); it.Valid(); it.Next() {
		if err := sst.FlushStream(it); err != nil {
			sst.Abort()
			return nil, err
		}
	}
	if err := sst.FinishFlush(); err != nil {
		sst.Abort()
		return nil, err
	}
	sst.Close()
	return sst, nil
}

// FlushMemTable writes a memtable to L0 and then drops it from memory. On error
// the memtable is kept and still serves reads.
func (storage *Storage) FlushMemTable(memTable memtable.Memtable) error {
	newFileNum := atomic.AddUint64(&storage.manifest.maxSStFileNum, 1)
	sst, err := writeMemtable(memTable, newFileNum)
	if err != nil {
		return err
	}

	manifestOps := make([]ManifestOp, 1)
	manifestOps[0] = ManifestOp{
		minKey:     sst.MinKey,
		maxKey:     sst.MaxKey,
		sstFileNum: newFileNum,
		sstSize:    sst.SstSize,
		entryType:  contsants.PutEntry,
		level:      uint32(0),
		minLsn:     sst.MinLsn,
		maxLsn:     sst.MaxLsn,
	}
	//TODO: rotate manifest on size full
	err = storage.manifest.AppendToManifest(&ManifestEntry{manifestOps: manifestOps, maxLsn: manifestOps[0].maxLsn})
	if err != nil {
		if !errors.Is(err, errManifestBroken) {
			sstable.Remove(newFileNum)
		}
		return err
	}

	if storage.ctx.Err() != nil {
		return nil
	}

	storage.manifest.appendMu.Lock()
	compactionQ := *storage.compactionQPtr.Load()
	plan := storage.picker.Pick(storage.manifest.currentVersion.Levels, compactionQ)

	if plan != nil && storage.ValidatePlan(plan) {
		newCompactionQ := append(slices.Clone(compactionQ), plan)
		storage.compactionQPtr.Store(&newCompactionQ)
		storage.manifest.appendMu.Unlock()
		select {
		case <-storage.ctx.Done():
			return nil
		case storage.compactionQueue <- plan:
		}

	} else {
		storage.manifest.appendMu.Unlock()
	}

	storage.mu.Lock()
	defer storage.mu.Unlock()
	oldMtQ := *storage.mtQPtr.Load()
	newMtQ := slices.DeleteFunc(slices.Clone(oldMtQ), func(m memtable.Memtable) bool { return m == memTable })
	storage.mtQPtr.Store(&newMtQ)
	return nil
}
