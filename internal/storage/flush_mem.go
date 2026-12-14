package storage

import (
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	contsants "github.com/ssg2526/shunya/internal/constants"
	"github.com/ssg2526/shunya/internal/memtable"
	"github.com/ssg2526/shunya/internal/sstable"
)

func (storage *Storage) StartFlushLoop() {
	go func() {
		for memTable := range storage.flushQueue {
			fmt.Printf("Flushing mem\n")
			storage.FlushMemTable(memTable)
		}
	}()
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
				// TODO: fix this, for correctness as well for high write throught when the writes are having mor vol than flushing SST
				storage.flushQueue <- memToflush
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
	sstable := sstable.OpenSSTable(newFileNum)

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
	err := storage.manifest.AppendToManifest(&ManifestEntry{manifestOps: manifestOps, maxLsn: manifestOps[0].maxLsn})
	if err != nil {
		fmt.Println("append to manifest err", err)
	}

	storage.manifest.appendMu.Lock()
	plan := storage.picker.Pick(storage.manifest.currentVersion.Levels)

	if plan != nil && storage.ValidatePlan(plan) {
		compactionQ := *storage.compactionQPtr.Load()
		newCompactionQ := append(slices.Clone(compactionQ), plan)
		storage.compactionQPtr.Store(&newCompactionQ)
		storage.manifest.appendMu.Unlock()
		storage.compactionQueue <- plan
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
