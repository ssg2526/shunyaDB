package storage

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"slices"
	"sync/atomic"

	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/compaction"
	"github.com/ssg2526/shunyaDB/internal/iterator"
	"github.com/ssg2526/shunyaDB/internal/sstable"
)

type CompactionPicker interface {
	Pick(levels [][]sstable.SSTableMeta, currentBuysFiles []*compaction.Plan) *compaction.Plan
}

func (storage *Storage) StartCompactionCleanerWorker() {
	for {
		select {
		case <-storage.compactionCleanTicker.C:
			storage.manifest.appendMu.Lock()
			manPtr := storage.manifest.versionHead.Next
			tmpHead := storage.manifest.versionHead
			currVersion := storage.manifest.currentVersion
			storage.manifest.appendMu.Unlock()
			for manPtr != currVersion && manPtr.refCounter.Load() == 0 {
				for _, staleSstNum := range manPtr.staleSstFileList {
					err := os.Remove(path.Join(storage.dataDir, fmt.Sprintf("%016d", staleSstNum)+".sst"))
					if err != nil {
						slog.Error("couldn't delete sstable ", "sstableNum", staleSstNum, "err", err)
						tmpHead.Next = manPtr
						tmpHead = manPtr
					}
				}
				manPtr = manPtr.Next
			}
			if tmpHead != storage.manifest.versionHead {
				storage.manifest.versionHead.Next = tmpHead
			} else {
				storage.manifest.versionHead.Next = manPtr
			}

		case <-storage.ctx.Done():
			return
		}
	}
}

func (storage *Storage) StartCompactionLoop() {
	for {
		select {
		case compactionPlan := <-storage.compactionQueue:
			storage.RunCompaction(compactionPlan)
			storage.manifest.appendMu.Lock()
			compactionQ := *storage.compactionQPtr.Load()
			compactionQPostRm := slices.DeleteFunc(slices.Clone(compactionQ), func(p *compaction.Plan) bool { return p == compactionPlan })
			NewPlan := storage.picker.Pick(storage.manifest.currentVersion.Levels, compactionQ)

			for NewPlan != nil && storage.ValidatePlan(NewPlan) {
				newCompactionQ := append(slices.Clone(compactionQPostRm), NewPlan)
				storage.compactionQPtr.Store(&newCompactionQ)
				storage.manifest.appendMu.Unlock()
				storage.RunCompaction(NewPlan)
				storage.manifest.appendMu.Lock()
				compactionQ = *storage.compactionQPtr.Load()
				compactionQPostRm = slices.DeleteFunc(slices.Clone(compactionQ), func(p *compaction.Plan) bool { return p == NewPlan })
				NewPlan = storage.picker.Pick(storage.manifest.currentVersion.Levels, compactionQ)
			}
			storage.compactionQPtr.Store(&compactionQPostRm)
			storage.manifest.appendMu.Unlock()

		case <-storage.ctx.Done():
			return
		}
	}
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
	if plan == nil || len(plan.InputFileNums) == 0 {
		return false
	}

	mergedFiles := append(plan.InputFileNums, plan.OutputFileNums...)
	compactionQ := storage.compactionQPtr.Load()

	for _, planQ := range *compactionQ {
		for _, fileNum := range mergedFiles {
			if slices.Contains(planQ.InputFileNums, fileNum) || slices.Contains(planQ.OutputFileNums, fileNum) {
				return false
			}
		}
	}
	return true
}

func (storage *Storage) RunCompaction(plan *compaction.Plan) {
	sstIterators := make([]iterator.Iterator, 0)
	mergedFiles := append(plan.InputFileNums, plan.OutputFileNums...)
	for _, fileNum := range mergedFiles {
		it := sstable.NewIterator(storage.ctx, fileNum, storage.cacheManager, constants.Range)
		sstIterators = append(sstIterators, it)
	}
	mIt := iterator.NewMergeIterator(sstIterators)
	mIt.First()

	manifestEntry := &ManifestEntry{
		manifestOps: make([]ManifestOp, 0),
	}
	prev := constants.InternalKey{Key: nil}

	if mIt.Error() != nil {
		mIt.Close()
		return
	}

	var sst *sstable.SSTable

	for mIt.Valid() && mIt.Error() == nil {
		if (prev.Key != nil && bytes.Equal(mIt.Key().Key, prev.Key)) ||
			(mIt.Key().EntryType == constants.DelEntry && plan.DropTombstones) {
			prev = mIt.Key()
			mIt.Next()
			continue
		}
		if sst == nil {
			newFileNum := atomic.AddUint64(&storage.manifest.maxSStFileNum, 1)
			sst = sstable.OpenSSTable(newFileNum)
		}
		prev = mIt.Key()
		sst.FlushStream(mIt)

		if sst.CurrOffset >= uint64(plan.TargetFileSize) {
			sst.FinishFlush()
			appendPutOpToManifestEntry(sst, plan.OutputLevel, manifestEntry)
			sst.Close()

			sst = nil
		}
		mIt.Next()
	}

	if mIt.Error() != nil {
		mIt.Close()
		return
	}
	mIt.Close()

	if sst != nil {
		sst.FinishFlush()
		appendPutOpToManifestEntry(sst, plan.OutputLevel, manifestEntry)
		sst.Close()
	}

	for _, sstFileNum := range plan.InputFileNums {
		appendDelOpToManifestEntry(sstFileNum, plan.InputLevel, manifestEntry)
	}
	for _, sstFileNum := range plan.OutputFileNums {
		appendDelOpToManifestEntry(sstFileNum, plan.OutputLevel, manifestEntry)
	}

	storage.manifest.AppendToManifest(manifestEntry)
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
	manifestEntry.maxLsn = max(manifestEntry.maxLsn, manifestOp.maxLsn)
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
