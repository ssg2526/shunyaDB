package storage

import (
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	contsants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/memtable"
	"github.com/ssg2526/shunyaDB/internal/sstable"
)

func (storage *Storage) StartFlushLoop() {
	for {
		select {
		case <-storage.ctx.Done():
			return
		case memtable := <-storage.flushQueue:
			slog.Info("Flushing mem")
			storage.FlushMemTable(memtable)
		}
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

func (storage *Storage) FlushMemTable(memTable memtable.Memtable) {
	newFileNum := atomic.AddUint64(&storage.manifest.maxSStFileNum, 1)
	sstable, err := sstable.OpenSSTable(newFileNum)
	if err != nil {
		slog.Error("unable to open sstable for flush mem", "err", err)
		return
	}

	it := memTable.NewRawIterator()

	it.First()
	for it.Valid() {
		sstable.FlushStream(it)
		it.Next()
	}
	sstable.FinishFlush()

	// flushResult := sstable.Flush(memTable)

	manifestOps := make([]ManifestOp, 1)
	manifestOps[0] = ManifestOp{
		minKey:     sstable.MinKey,
		maxKey:     sstable.MaxKey,
		sstFileNum: newFileNum,
		sstSize:    sstable.SstSize,
		entryType:  contsants.PutEntry,
		level:      uint32(0),
		minLsn:     sstable.MinLsn,
		maxLsn:     sstable.MaxLsn,
	}
	//TODO: rotate manifest on size full
	err = storage.manifest.AppendToManifest(&ManifestEntry{manifestOps: manifestOps, maxLsn: manifestOps[0].maxLsn})
	if err != nil {
		slog.Error("append to manifest err", "err", err)
	}

	if storage.ctx.Err() != nil {
		return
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
			sstable.Close()
			return
		case storage.compactionQueue <- plan:
		}

	} else {
		storage.manifest.appendMu.Unlock()
	}

	sstable.Close()

	storage.mu.Lock()
	defer storage.mu.Unlock()
	oldMtQ := *storage.mtQPtr.Load()
	newMtQ := slices.DeleteFunc(slices.Clone(oldMtQ), func(m memtable.Memtable) bool { return m == memTable })
	storage.mtQPtr.Store(&newMtQ)
}
