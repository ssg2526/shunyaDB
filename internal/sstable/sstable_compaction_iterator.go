package sstable

import (
	"context"
	"errors"

	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/iterator"
)

type SSTCompactionIterator struct {
	sstFileNum    uint64
	sstRead       *SSTableRead
	sstIndex      *SSTIndex
	blocksBatch   []*SSTBlock
	maxIndexPos   int32
	currBlockIdx  int
	blockEntryPos int32
	err           error
	valid         bool
	ctx           context.Context
}

const BLOCK_BATCH_SIZE = 64

func NewCompactionIterator(ctx context.Context, sstFileNum uint64) iterator.Iterator {
	sstableIterator := &SSTCompactionIterator{
		sstFileNum: sstFileNum,
		err:        nil,
		ctx:        ctx,
	}
	sstableIterator.blocksBatch = make([]*SSTBlock, 0, BLOCK_BATCH_SIZE)

	return sstableIterator
}

func (it *SSTCompactionIterator) Valid() bool {
	return it.valid
}

func (it *SSTCompactionIterator) SeekGE(key []byte, lsn constants.LsnType) {
	//not needed for compaction iterator
	it.valid = false
	it.err = errors.New("SeekGE is no available for this iterator")
}

func (it *SSTCompactionIterator) First() {
	it.valid = false
	if it.sstIndex == nil {
		if err := it.loadIndex(); err != nil {
			it.err = err
			return
		}
	}

	if err := it.loadBlockBatchFrom(0); err != nil {
		it.err = err
		return
	}

	it.currBlockIdx = 0
	it.blockEntryPos = 0
	it.valid = true

}

func (it *SSTCompactionIterator) Next() {
	if !it.Valid() {
		return
	}
	it.valid = false

	if it.blockEntryPos < int32(len(it.blocksBatch[it.currBlockIdx].Entries)-1) {
		it.blockEntryPos += 1
		it.valid = true
		return
	}

	if it.currBlockIdx < len(it.blocksBatch)-1 {
		it.currBlockIdx += 1
		it.blockEntryPos = 0
		it.valid = true
		return
	}

	if err := it.loadBlockBatchFrom(int32(it.maxIndexPos) + 1); err != nil {
		it.err = err
		return
	}
	if len(it.blocksBatch) > 0 {
		it.currBlockIdx = 0
		it.blockEntryPos = 0
		it.valid = true
	}

}

func (it *SSTCompactionIterator) Key() constants.InternalKey {
	if !it.Valid() {
		return constants.InternalKey{}
	}
	return it.blocksBatch[it.currBlockIdx].Entries[it.blockEntryPos].internalKey
}

func (it *SSTCompactionIterator) Value() []byte {
	if !it.Valid() {
		return nil
	}
	return it.blocksBatch[it.currBlockIdx].Entries[it.blockEntryPos].value
}

func (it *SSTCompactionIterator) Error() error {
	return it.err
}

func (it *SSTCompactionIterator) Close() {
	if it.sstRead != nil {
		it.sstRead.Release()
		it.sstRead = nil
	}
}

func (it *SSTCompactionIterator) loadIndex() error {
	if it.sstRead == nil {
		sstRead, err := it.loadSStable()
		if err != nil {
			return err
		}
		it.sstRead = sstRead
	}
	sstIndex, err := it.sstRead.LoadIndex(it.sstRead.SstFile)
	if err != nil {
		return err
	}
	it.sstIndex = sstIndex
	return nil
}

func (it *SSTCompactionIterator) loadSStable() (*SSTableRead, error) {
	select {
	case <-it.ctx.Done():
		return nil, errors.New("Context cancelled, not opening sst file")
	default:
		return OpenSSTableRead(it.sstFileNum)
	}
}

func (it *SSTCompactionIterator) loadBlockBatchFrom(indexPosFrom int32) error {
	select {
	case <-it.ctx.Done():
		return errors.New("Context cancelled, not loading new block")
	default:
		it.blocksBatch = it.blocksBatch[:0]
		if indexPosFrom >= int32(len(it.sstIndex.IndexEntries)) {
			return nil
		}
		indexPos := indexPosFrom
		maxIndexPosToBeRed := min(indexPos+BLOCK_BATCH_SIZE, int32(len(it.sstIndex.IndexEntries)))

		blocksBatch, err := it.sstRead.LoadBlockBatch(it.sstRead.SstFile, it.sstIndex.IndexEntries[indexPos:maxIndexPosToBeRed])
		if err != nil {
			return err
		}
		it.blocksBatch = blocksBatch
		indexPos = maxIndexPosToBeRed
		it.maxIndexPos = indexPos - 1
		return nil
	}
}
