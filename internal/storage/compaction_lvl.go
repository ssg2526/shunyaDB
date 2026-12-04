package storage

import (
	"bytes"
	"sync/atomic"

	"github.com/ssg2526/shunya/config"
	constants "github.com/ssg2526/shunya/internal/constants"
	"github.com/ssg2526/shunya/internal/iterator"
	"github.com/ssg2526/shunya/internal/sstable"
)

func (storage *Storage) Compact(sstIterators []iterator.Iterator) {
	mIt := iterator.NewMergeIterator(sstIterators)
	mIt.First()

	prev := constants.InternalKey{Key: nil}

	newFileNum := atomic.AddUint64(&storage.manifest.maxSStFileNum, 1)
	sst := sstable.OpenSSTable(newFileNum)

	for mIt.Valid() {
		if prev.Key != nil && bytes.Equal(mIt.Key().Key, prev.Key) {
			mIt.Next()
			continue
		}
		prev = mIt.Key()
		sst.FlushStream(mIt)

		if sst.CurrOffset >= uint32(config.ShunyaConfigs.SSTableFlushThresholdByte) {
			sst.FinishFlush()
			sst.Close()
			newFileNum := atomic.AddUint64(&storage.manifest.maxSStFileNum, 1)
			sst = sstable.OpenSSTable(newFileNum)
		}
		mIt.Next()
	}
	sst.FinishFlush()

}
