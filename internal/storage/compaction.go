package storage

import (
	"bytes"
	"errors"
	"slices"
	"sync/atomic"

	"github.com/ssg2526/shunya/internal/compaction"
	constants "github.com/ssg2526/shunya/internal/constants"
	"github.com/ssg2526/shunya/internal/iterator"
	"github.com/ssg2526/shunya/internal/sstable"
)

type CompactionPicker interface {
	Pick(levels [][]sstable.SSTableMeta) *compaction.Plan
}

func (storage *Storage) StartCompactionLoop() {
	go func() {
		for compactionPlan := range storage.compactionQueue {
			storage.RunCompaction(compactionPlan)
		}
	}()
}

func newPicker(strategy constants.CompactionStrategy) (CompactionPicker, error) {
	switch strategy {
	case constants.Level:
		return compaction.NewLevelPicker(), nil
	default:
		return nil, errors.New("unknown compaction strategy")
	}
}

func (storage *Storage) ValidatePlan(plan *compaction.Plan) bool {
	compactionQ := storage.compactionQPtr.Load()

	for _, planQ := range *compactionQ {
		for _, fileNum := range plan.FileNums {
			if slices.Contains(planQ.FileNums, fileNum) {
				return false
			}
		}
	}
	return true
}

func (storage *Storage) RunCompaction(plan *compaction.Plan) {
	sstIterators := make([]iterator.Iterator, 0)
	for _, fileNum := range plan.FileNums {
		it := sstable.NewIterator(storage.ctx, fileNum, storage.cacheManager, constants.Range)
		sstIterators = append(sstIterators, it)
	}
	mIt := iterator.NewMergeIterator(sstIterators)
	mIt.First()

	manifestEntry := &ManifestEntry{
		manifestOps: make([]ManifestOp, 0),
	}
	prev := constants.InternalKey{Key: nil}

	var sst *sstable.SSTable

	for mIt.Valid() {
		if sst == nil {
			newFileNum := atomic.AddUint64(&storage.manifest.maxSStFileNum, 1)
			sst = sstable.OpenSSTable(newFileNum)
		}
		if (prev.Key != nil && bytes.Equal(mIt.Key().Key, prev.Key)) ||
			(mIt.Key().EntryType == constants.DelEntry && plan.DropTombstones) {
			mIt.Next()
			continue
		}
		prev = mIt.Key()
		sst.FlushStream(mIt)

		if sst.CurrOffset >= uint32(plan.TargetFileSize) {
			sst.FinishFlush()
			appendPutOpToManifestEntry(sst, plan.OutputLevel, manifestEntry)
			sst.Close()

			sst = nil
		}
		mIt.Next()
	}

	if sst != nil {
		sst.FinishFlush()
		appendPutOpToManifestEntry(sst, plan.OutputLevel, manifestEntry)
		sst.Close()
	}

	for _, sstFileNum := range plan.FileNums {
		appendDelOpToManifestEntry(sstFileNum, plan.OutputLevel, manifestEntry)
	}

	storage.manifest.AppendToManifest(manifestEntry)

	storage.manifest.appendMu.Lock()
	NewPlan := storage.picker.Pick(storage.manifest.currentVersion.Levels)

	if NewPlan != nil && storage.ValidatePlan(NewPlan) {
		compactionQ := *storage.compactionQPtr.Load()
		newCompactionQ := append(slices.Clone(compactionQ), NewPlan)
		storage.compactionQPtr.Store(&newCompactionQ)
		storage.manifest.appendMu.Unlock()
		storage.compactionQueue <- NewPlan
	} else {
		storage.manifest.appendMu.Unlock()
	}

}

func appendPutOpToManifestEntry(sst *sstable.SSTable, targetLvl int, manifestEntry *ManifestEntry) {
	manifestOp := ManifestOp{
		sstFileNum: sst.SstFileNum,
		sstSize:    sst.SstSize,
		entryType:  constants.PutEntry,
		level:      uint32(targetLvl),
		minKey:     sst.MinKey,
		maxKey:     sst.MaxKey,
		minLsn:     sst.MinLsn,
		maxLsn:     sst.MaxLsn,
	}
	manifestEntry.manifestOps = append(manifestEntry.manifestOps, manifestOp)
}

func appendDelOpToManifestEntry(sstFileNum uint64, targetLvl int, manifestEntry *ManifestEntry) {
	manifestOp := ManifestOp{
		sstFileNum: sstFileNum,
		entryType:  constants.DelEntry,
		level:      uint32(targetLvl),
	}
	manifestEntry.manifestOps = append(manifestEntry.manifestOps, manifestOp)
}
