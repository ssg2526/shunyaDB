package sstable

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/maypok86/otter/v2"
	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/iterator"
)

type SSTableIterator struct {
	sstFileNum    uint64
	sstRead       *SSTableRead
	mode          constants.IteratorMode
	cacheManager  *CacheManager
	sstIndex      *SSTIndex
	sstBlock      *SSTBlock
	indexEntryPos int32
	blockEntryPos int32
	err           error
	valid         bool
	ctx           context.Context
}

func NewIterator(ctx context.Context, sstFileNum uint64, cacheManager *CacheManager, mode constants.IteratorMode) iterator.Iterator {
	sstableIterator := &SSTableIterator{
		sstFileNum:   sstFileNum,
		cacheManager: cacheManager,
		err:          nil,
		ctx:          ctx,
		mode:         mode,
	}

	return sstableIterator
}

func (it *SSTableIterator) Valid() bool {
	return it.valid
}

func (it *SSTableIterator) SeekGE(key []byte, lsn constants.LsnType) {
	it.valid = false
	if it.sstIndex == nil {
		err := it.loadSstableIndex()
		if err != nil {
			it.err = err
			return
		}
	}

	if it.mode == constants.Point {
		indexEntryPos, ok := it.sstIndex.FindBlock(key, lsn)
		if !ok {
			return
		}
		it.indexEntryPos = indexEntryPos
	} else if it.mode == constants.Range {
		indexEntryPos, ok := it.sstIndex.FindRangeStartBlock(key, lsn)
		if !ok {
			return
		}
		it.indexEntryPos = indexEntryPos
	}

	sstBlock, err := it.loadBlockAt(it.indexEntryPos)
	if err != nil {
		it.err = err
		return
	}

	if it.mode == constants.Range {
		blockPos, ok := sstBlock.SearchForRange(key, lsn)
		if !ok {
			// everything in this block sorts before (key, lsn). If it is the last
			// block, the file has nothing to return and the iterator stays invalid.
			if it.indexEntryPos+1 >= int32(len(it.sstIndex.IndexEntries)) {
				return
			}
			it.indexEntryPos += 1
			if sstBlock, err = it.loadBlockAt(it.indexEntryPos); err != nil {
				it.err = err
				return
			}
			blockPos = 0
		}

		it.blockEntryPos = blockPos
		it.sstBlock = sstBlock
		it.valid = true
		return
	}

	blockPos, ok := sstBlock.Search(key, lsn)
	if !ok && it.indexEntryPos+1 < int32(len(it.sstIndex.IndexEntries)) {
		it.indexEntryPos += 1
		sstBlock, err = it.loadBlockAt(it.indexEntryPos)
		if err != nil {
			it.err = err
			return
		}
		blockPos, ok = sstBlock.Search(key, lsn)
	}

	if !ok {
		return
	}

	it.blockEntryPos = blockPos
	it.sstBlock = sstBlock
	it.valid = true
}

func (it *SSTableIterator) Next() {
	if !it.Valid() {
		return
	}
	it.valid = false

	if it.blockEntryPos < int32(len(it.sstBlock.Entries)-1) {
		it.blockEntryPos += 1
		it.valid = true
		return
	}

	if it.indexEntryPos >= int32(len(it.sstIndex.IndexEntries))-1 && it.blockEntryPos >= int32(len(it.sstBlock.Entries)-1) {

		return
	}

	it.indexEntryPos += 1

	sstBlock, err := it.loadBlockAt(it.indexEntryPos)
	if err != nil {
		it.err = err
		return
	}

	it.blockEntryPos = 0
	it.sstBlock = sstBlock
	it.valid = true
}

func (it *SSTableIterator) First() {
	it.valid = false
	if it.sstIndex == nil {
		err := it.loadSstableIndex()
		if err != nil {
			it.err = err
			return
		}
	}

	it.indexEntryPos = 0

	sstBlock, err := it.loadBlockAt(it.indexEntryPos)
	if err != nil {
		it.err = err
		return
	}

	it.blockEntryPos = 0
	it.sstBlock = sstBlock
	it.valid = true
}

// loads the data block pointed to by the given index entry, via the block cache
func (it *SSTableIterator) loadBlockAt(indexEntryPos int32) (*SSTBlock, error) {
	indexEntry := it.sstIndex.IndexEntries[indexEntryPos]
	blockCacheKey := BlockCacheKey{
		sstFileNum:  it.sstFileNum,
		blockOffset: indexEntry.BlockOffset,
		blockLen:    indexEntry.BlockLen,
	}

	return it.cacheManager.BlockCache.Get(it.ctx, blockCacheKey,
		otter.LoaderFunc[BlockCacheKey, *SSTBlock](it.sstBlockLoader))
}

func (it *SSTableIterator) Key() constants.InternalKey {
	if !it.Valid() {
		return constants.InternalKey{}
	}
	return it.sstBlock.Entries[it.blockEntryPos].internalKey
}

func (it *SSTableIterator) Value() []byte {
	if !it.Valid() {
		return nil
	}
	blockEntry := it.sstBlock.Entries[it.blockEntryPos]
	return blockEntry.value
}

func (it *SSTableIterator) Error() error {
	return it.err
}

func (it *SSTableIterator) Close() {
	if it.sstRead != nil {
		it.sstRead.Release()
		it.sstRead = nil
	}
}

func (it *SSTableIterator) sstFile(ctx context.Context) (*SSTableRead, error) {
	if it.sstRead != nil {
		return it.sstRead, nil
	}
	sstableRead, err := it.cacheManager.OpenSstCache.Get(ctx, it.sstFileNum,
		otter.LoaderFunc[uint64, *SSTableRead](it.sstReadFileLoader))

	if err != nil {
		return nil, err
	}
	if sstableRead.TryAcquire() {
		it.sstRead = sstableRead
		return it.sstRead, nil
	}

	return nil, fmt.Errorf("unable to pin sst file %d", it.sstFileNum)
}

func (it *SSTableIterator) sstBlockLoader(ctx context.Context, blockCacheKey BlockCacheKey) (*SSTBlock, error) {
	_, err := it.sstFile(ctx)
	if err != nil {
		return nil, err
	}

	return it.sstRead.LoadBlock(it.sstRead.SstFile, blockCacheKey.blockOffset, blockCacheKey.blockLen)
}

func (it *SSTableIterator) sstIndexLoader(ctx context.Context, sstFileNum uint64) (*SSTIndex, error) {
	_, err := it.sstFile(ctx)
	if err != nil {
		return nil, err
	}

	return it.sstRead.LoadIndex(it.sstRead.SstFile)
}

func (it *SSTableIterator) sstReadFileLoader(ctx context.Context, sstFileNum uint64) (*SSTableRead, error) {
	select {
	case <-ctx.Done():
		return nil, errors.New("Context cancelled, not opening sstable file")
	default:
		return OpenSSTableRead(sstFileNum)
	}
}

func (it *SSTableIterator) loadSstableIndex() error {
	sstIndex, err := it.cacheManager.SstIndexCache.Get(it.ctx, it.sstFileNum,
		otter.LoaderFunc[uint64, *SSTIndex](it.sstIndexLoader))

	if err != nil {
		slog.Error("unable to load sstable index", "err", err)
		return err
	}
	it.sstIndex = sstIndex
	return nil
}
