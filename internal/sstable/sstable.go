package sstable

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc64"
	"log/slog"
	"math"
	"os"
	"path"
	"sort"
	"sync/atomic"

	"github.com/maypok86/otter/v2"
	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/iterator"
)

const (
	VERSION = uint16(1)
)

type SSTable struct {
	sstFile        *os.File
	bufWriter      *bufio.Writer
	compressedBuff []byte
	headerOffset   uint32
	footerOffset   uint32
	dataOffset     uint32
	SstFileNum     uint64
	sstIndex       *SSTIndex
	currBlock      *SSTBlock
	currBlockSize  int
	CurrOffset     uint64
	MinKey         []byte
	MaxKey         []byte
	MinLsn         constants.LsnType
	MaxLsn         constants.LsnType
	SstSize        uint64
}

type SSTableMeta struct {
	MinKey     []byte
	MaxKey     []byte
	SstFileNum uint64
	SstSize    uint64
	MinLsn     constants.LsnType
	MaxLsn     constants.LsnType
}

type SSTableRead struct {
	SstFile       *os.File
	SstFileNum    uint64
	RefCounter    atomic.Int32
	blockCache    *otter.Cache[BlockCacheKey, SSTBlock]
	sstIndexCache *otter.Cache[uint64, SSTIndex]
	openSstCache  *otter.Cache[uint64, *SSTableRead]
}

type SSTBlock struct {
	BlockLen        uint32
	EntryCount      uint32
	compressionType constants.CompressionType
	Entries         []SSTBlockEntry
	Checksum        uint64
}

type SSTBlockEntry struct {
	internalKey constants.InternalKey
	value       []byte
}

type SSTFooter struct {
	indexOffset uint64
	indexSize   uint32
	version     uint16
	magic       [8]byte
}

type SSTIndex struct {
	IndexEntries []SSTIndexEntry
	IndexSize    uint32
	Checksum     uint64
}

type SSTIndexEntry struct {
	BlockLen    uint32
	OriginalLen uint32
	BlockOffset uint32
	Key         []byte            // composite key: user key of the block's first entry
	Lsn         constants.LsnType // lsn of the block's first entry, for the same reason
}

type FlushResult struct {
	MinKey []byte
	MaxKey []byte
	MinLsn constants.LsnType
	MaxLsn constants.LsnType
}

func OpenSSTable(fileNum uint64) (*SSTable, error) {
	sstFile, err := os.OpenFile(path.Join(config.ShunyaConfigs.DataDir, fmt.Sprintf("%016d", fileNum)+".sst"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		slog.Error("open new sstable file err", "err", err)
	}
	sstable := &SSTable{
		sstFile:        sstFile,
		bufWriter:      bufio.NewWriterSize(sstFile, config.ShunyaConfigs.SSTWriteBufferSize),
		compressedBuff: make([]byte, 0, SSTABLE_BLOCK_SIZE_BYTES),
		SstFileNum:     fileNum,
	}

	return sstable, nil
}

func OpenSSTableRead(fileNum uint64) (*SSTableRead, error) {
	sstFile, err := os.OpenFile(path.Join(config.ShunyaConfigs.DataDir, fmt.Sprintf("%016d", fileNum)+".sst"), os.O_RDONLY, 0444)
	if err != nil {
		slog.Error("open new sstable file err", "err", err)
		return &SSTableRead{}, err
	}

	sstableRead := &SSTableRead{
		SstFile:    sstFile,
		SstFileNum: fileNum,
	}
	sstableRead.RefCounter.Store(1)

	return sstableRead, nil
}

func (sstable *SSTable) Close() {
	sstable.sstFile.Close()
}

func (sstable *SSTable) FlushStream(it iterator.Iterator) {
	if sstable.currBlock == nil {
		sstable.currBlock = &SSTBlock{
			Entries: make([]SSTBlockEntry, 0),
		}

		sstable.currBlockSize = 0
		sstable.CurrOffset = uint64(0)
		sstable.MinLsn = constants.LsnType(math.MaxInt64)
		sstable.MaxLsn = constants.LsnType(0)
		sstable.MaxKey = []byte(nil)
	}

	internalKey := it.Key()
	value := it.Value()

	sstBlockEntry := SSTBlockEntry{
		internalKey: internalKey,
		value:       value,
	}

	sstable.MinLsn = min(it.Key().Lsn, sstable.MinLsn)
	sstable.MaxLsn = max(it.Key().Lsn, sstable.MaxLsn)

	sstable.currBlock.Entries = append(sstable.currBlock.Entries, sstBlockEntry)
	sstable.currBlockSize += constants.UvarintLen(uint64(len(internalKey.Key))) +
		constants.UvarintLen(uint64(len(value))) +
		len(internalKey.Key) + LSN_SIZE + ENTRY_TYPE_SIZE + len(value)

	if sstable.currBlockSize >= SSTABLE_BLOCK_SIZE_BYTES {

		sstable.currBlock.EntryCount = uint32(len(sstable.currBlock.Entries))
		marshalledData, entryCount := MarshalSSTDataBlock(sstable.currBlock)
		sstable.currBlock.EntryCount = entryCount

		finalBytesToWrite := sstable.encodeAndUpdateBlockData(marshalledData)
		bytesWritten, err := sstable.bufWriter.Write(finalBytesToWrite)
		if err != nil {
			//log
			return
		}

		if sstable.sstIndex == nil {
			sstable.sstIndex = &SSTIndex{
				IndexEntries: make([]SSTIndexEntry, 0),
			}
		}

		indexEntry := SSTIndexEntry{
			BlockLen:    uint32(bytesWritten),
			OriginalLen: uint32(len(marshalledData) + BLOCK_TRAILER_SIZE),
			BlockOffset: uint32(sstable.CurrOffset),
			Key:         sstable.currBlock.Entries[0].internalKey.Key,
			Lsn:         sstable.currBlock.Entries[0].internalKey.Lsn,
		}

		sstable.sstIndex.IndexEntries = append(sstable.sstIndex.IndexEntries, indexEntry)
		sstable.CurrOffset += uint64(bytesWritten)
		sstable.currBlockSize = 0
		sstable.currBlock = &SSTBlock{
			Entries: make([]SSTBlockEntry, 0),
		}
	}

	sstable.MaxKey = it.Key().Key
}

func (sstable *SSTable) FinishFlush() {
	if sstable.currBlockSize > 0 {
		sstable.currBlock.EntryCount = uint32(len(sstable.currBlock.Entries))

		marshalledData, entryCount := MarshalSSTDataBlock(sstable.currBlock)
		sstable.currBlock.EntryCount = entryCount

		finalBytesToWrite := sstable.encodeAndUpdateBlockData(marshalledData)

		bytesWritten, err := sstable.bufWriter.Write(finalBytesToWrite)
		if err != nil {
			//log
			return
		}
		indexEntry := SSTIndexEntry{
			BlockLen:    uint32(bytesWritten),
			OriginalLen: uint32(len(marshalledData) + BLOCK_TRAILER_SIZE),
			BlockOffset: uint32(sstable.CurrOffset),
			Key:         sstable.currBlock.Entries[0].internalKey.Key,
			Lsn:         sstable.currBlock.Entries[0].internalKey.Lsn,
		}
		sstable.CurrOffset += uint64(bytesWritten)

		if sstable.sstIndex == nil {
			sstable.sstIndex = &SSTIndex{
				IndexEntries: make([]SSTIndexEntry, 0),
			}
		}

		sstable.sstIndex.IndexEntries = append(sstable.sstIndex.IndexEntries, indexEntry)
	}

	sstable.MinKey = bytes.Clone(sstable.sstIndex.IndexEntries[0].Key)
	sstable.MaxKey = bytes.Clone(sstable.MaxKey)
	marshalledIndexData := MarshalSSTIndex(sstable.sstIndex)
	sstable.bufWriter.Write(marshalledIndexData)

	sstFooter := &SSTFooter{
		indexOffset: sstable.CurrOffset,
		indexSize:   sstable.sstIndex.IndexSize,
		version:     VERSION,
	}
	marshalledFooterData := MarshalSSTFooter(sstFooter)
	sstable.SstSize = sstable.CurrOffset + uint64(sstable.sstIndex.IndexSize) + INDEX_FOOTER_SIZE_BYTES

	sstable.bufWriter.Write(marshalledFooterData)
	sstable.bufWriter.Flush()
	sstable.sstFile.Sync()
}

func compareInternalKey(key []byte, lsn constants.LsnType, targetKey []byte, targetLsn constants.LsnType) int {
	if c := bytes.Compare(key, targetKey); c != 0 {
		return c
	}
	return cmp.Compare(targetLsn, lsn)
}

func (sstable *SSTable) encodeAndUpdateBlockData(marshalledData []byte) []byte {

	compressedBytes := compressBlock(marshalledData, sstable.compressedBuff)
	footerBytes := make([]byte, BLOCK_TRAILER_SIZE)
	binary.LittleEndian.PutUint32(footerBytes[:ENTRY_COUNT_SIZE], sstable.currBlock.EntryCount)

	var finalBytesToWrite []byte
	if len(compressedBytes) < len(marshalledData) {
		sstable.currBlock.compressionType = constants.ZSTD
		footerBytes[ENTRY_COUNT_SIZE] = byte(sstable.currBlock.compressionType)

		finalBytesToWrite = append(compressedBytes, footerBytes...)

	} else {
		sstable.currBlock.compressionType = constants.NONE
		footerBytes[ENTRY_COUNT_SIZE] = byte(sstable.currBlock.compressionType)
		finalBytesToWrite = append(marshalledData, footerBytes...)
	}

	checksumStart := len(finalBytesToWrite) - CHECKSUM_SIZE
	checksum := crc64.Checksum(finalBytesToWrite[:checksumStart], crc64Table)
	binary.LittleEndian.PutUint64(finalBytesToWrite[checksumStart:], checksum)
	sstable.currBlock.Checksum = checksum

	return finalBytesToWrite
}

func (sstIndex *SSTIndex) FindBlock(key []byte, snapshotLsn constants.LsnType) (int32, bool) {
	entries := sstIndex.IndexEntries
	i := sort.Search(len(entries), func(i int) bool {
		return compareInternalKey(entries[i].Key, entries[i].Lsn, key, snapshotLsn) > 0
	})

	if i == 0 {
		if !bytes.Equal(entries[0].Key, key) {
			return -1, false
		}
		return 0, true
	}

	return int32(i - 1), true
}

func (sstIndex *SSTIndex) FindRangeStartBlock(startKey []byte, snapshotLsn constants.LsnType) (int32, bool) {
	entries := sstIndex.IndexEntries
	i := sort.Search(len(entries), func(i int) bool {
		return compareInternalKey(entries[i].Key, entries[i].Lsn, startKey, snapshotLsn) > 0
	})

	if i == 0 {
		return 0, true
	}

	return int32(i - 1), true
}

func (sstBlock *SSTBlock) Search(key []byte, snapshotLsn constants.LsnType) (int32, bool) {
	entries := sstBlock.Entries

	i := sort.Search(len(entries), func(i int) bool {
		internalKey := entries[i].internalKey
		return compareInternalKey(internalKey.Key, internalKey.Lsn, key, snapshotLsn) >= 0
	})

	if i < len(entries) {
		candidateEntry := entries[i].internalKey

		if bytes.Equal(candidateEntry.Key, key) {
			return int32(i), true
		}
	}

	return -1, false
}

func (sstBlock *SSTBlock) SearchForRange(key []byte, snapshotLsn constants.LsnType) (int32, bool) {
	entries := sstBlock.Entries

	i := sort.Search(len(entries), func(i int) bool {
		internalKey := entries[i].internalKey
		return compareInternalKey(internalKey.Key, internalKey.Lsn, key, snapshotLsn) >= 0
	})

	return int32(i), i < len(entries)
}

func (sstableRead *SSTableRead) LoadBlock(sstFile *os.File, blockOffset uint32, blockLen uint32, originalLen uint32) (*SSTBlock, error) {
	if blockLen < BLOCK_TRAILER_SIZE {
		return nil, fmt.Errorf("sst %d: block at offset %d is too small (%d bytes)", sstableRead.SstFileNum, blockOffset, blockLen)
	}

	blockBytes := make([]byte, blockLen)
	if _, err := sstFile.ReadAt(blockBytes, int64(blockOffset)); err != nil {
		return nil, err
	}

	checksumStart := blockLen - CHECKSUM_SIZE
	storedChecksum := binary.LittleEndian.Uint64(blockBytes[checksumStart:])
	if crc64.Checksum(blockBytes[:checksumStart], crc64Table) != storedChecksum {
		return nil, fmt.Errorf("sst %d: block at offset %d checksum mismatch", sstableRead.SstFileNum, blockOffset)
	}

	decompressedBlockBytes := make([]byte, 0, originalLen)
	compressionType := constants.CompressionType(blockBytes[checksumStart-1])

	if compressionType == constants.NONE {
		return UnMarshalSSTableBlock(blockBytes)
	}
	decompressedBlockBytes, err := decompressBlock(blockBytes[:blockLen-BLOCK_TRAILER_SIZE], decompressedBlockBytes)
	if err != nil {
		return nil, err
	}

	footerStart := blockLen - BLOCK_TRAILER_SIZE
	decompressedBlockBytes = append(decompressedBlockBytes, blockBytes[footerStart:]...)

	return UnMarshalSSTableBlock(decompressedBlockBytes)
}

// for compaction this is used for single fetch and will use page caches from OS better.
func (sstableRead *SSTableRead) LoadBlockBatch(sstFile *os.File, indexEntries []SSTIndexEntry) ([]*SSTBlock, error) {
	if len(indexEntries) == 0 {
		return nil, nil
	}

	firstEntry := indexEntries[0]
	lastEntry := indexEntries[len(indexEntries)-1]
	batchStart := firstEntry.BlockOffset
	batchEnd := lastEntry.BlockOffset + lastEntry.BlockLen
	if batchEnd < batchStart {
		return nil, fmt.Errorf("sst %d: last block at offset %d is before the first at %d", sstableRead.SstFileNum, lastEntry.BlockOffset, batchStart)
	}

	blocksBytes := make([]byte, batchEnd-batchStart)
	if _, err := sstFile.ReadAt(blocksBytes, int64(batchStart)); err != nil {
		return nil, err
	}

	sstBlocks := make([]*SSTBlock, 0, len(indexEntries))
	expectedOffset := batchStart
	for _, indexEntry := range indexEntries {
		if indexEntry.BlockOffset != expectedOffset {
			return nil, fmt.Errorf("sst %d: block at offset %d doesn't follow the previous block (expected offset %d)", sstableRead.SstFileNum, indexEntry.BlockOffset, expectedOffset)
		}
		if indexEntry.BlockLen < BLOCK_TRAILER_SIZE {
			return nil, fmt.Errorf("sst %d: block at offset %d is too small (%d bytes)", sstableRead.SstFileNum, indexEntry.BlockOffset, indexEntry.BlockLen)
		}

		blockStart := indexEntry.BlockOffset - batchStart
		blockBytes := blocksBytes[blockStart : blockStart+indexEntry.BlockLen]

		checksumStart := indexEntry.BlockLen - CHECKSUM_SIZE
		storedChecksum := binary.LittleEndian.Uint64(blockBytes[checksumStart:])
		if crc64.Checksum(blockBytes[:checksumStart], crc64Table) != storedChecksum {
			return nil, fmt.Errorf("sst %d: block at offset %d checksum mismatch", sstableRead.SstFileNum, indexEntry.BlockOffset)
		}

		compressionType := constants.CompressionType(blockBytes[checksumStart-1])

		var sstBlock *SSTBlock
		var err error
		if compressionType == constants.NONE {
			sstBlock, err = UnMarshalSSTableBlock(blockBytes)
			if err != nil {
				return nil, err
			}
		} else {
			decompressedBlockBytes := make([]byte, 0, indexEntry.OriginalLen)

			decompressedBlockBytes, err = decompressBlock(blockBytes[:indexEntry.BlockLen-BLOCK_TRAILER_SIZE], decompressedBlockBytes)
			if err != nil {
				return nil, err
			}

			footerStart := indexEntry.BlockLen - BLOCK_TRAILER_SIZE
			decompressedBlockBytes = append(decompressedBlockBytes, blockBytes[footerStart:]...)

			sstBlock, err = UnMarshalSSTableBlock(decompressedBlockBytes)
			if err != nil {
				return nil, err
			}
		}
		sstBlocks = append(sstBlocks, sstBlock)

		expectedOffset = indexEntry.BlockOffset + indexEntry.BlockLen
	}

	return sstBlocks, nil
}

func (sstableRead *SSTableRead) LoadIndex(sstFile *os.File) (*SSTIndex, error) {
	sstFooter, err := sstableRead.readFooter(sstFile)
	if err != nil {
		//log
		return nil, err
	}
	return sstableRead.readIndex(sstFile, &sstFooter)
}

func (sstableRead *SSTableRead) readFooter(sstFile *os.File) (SSTFooter, error) {
	stat, err := sstFile.Stat()
	if err != nil {
		//log err
		return SSTFooter{}, err
	}
	footerBytes := make([]byte, INDEX_FOOTER_SIZE_BYTES)
	if _, err := sstFile.ReadAt(footerBytes, stat.Size()-INDEX_FOOTER_SIZE_BYTES); err != nil {
		return SSTFooter{}, err
	}

	footerByterOffset := 0
	indexOffset := binary.LittleEndian.Uint64(footerBytes[footerByterOffset:FOOTER_INDEX_OFFSET_SIZE])
	footerByterOffset += FOOTER_INDEX_OFFSET_SIZE
	indexLen := binary.LittleEndian.Uint32(footerBytes[footerByterOffset : footerByterOffset+FOOTER_INDEX_LEN_SIZE])
	footerByterOffset += FOOTER_INDEX_LEN_SIZE
	version := binary.LittleEndian.Uint16(footerBytes[footerByterOffset : footerByterOffset+FOOTER_VERSION_SIZE])
	footerByterOffset += FOOTER_VERSION_SIZE
	magic := footerBytes[footerByterOffset : footerByterOffset+FOOTER_MAGIC_SIZE]

	if len(magic) != 8 { //add magic num check as well
		return SSTFooter{}, errors.New("magic number mismatch file corrupted")
	}

	return SSTFooter{
		indexOffset: uint64(indexOffset),
		indexSize:   indexLen,
		version:     version,
		magic:       [8]byte(magic),
	}, nil
}

func (sstableRead *SSTableRead) readIndex(sstFile *os.File, sstFooter *SSTFooter) (*SSTIndex, error) {
	indexBytes := make([]byte, sstFooter.indexSize)
	if _, err := sstFile.ReadAt(indexBytes, int64(sstFooter.indexOffset)); err != nil {
		//log
		return nil, err
	}
	return UnMarshalSSTIndex(indexBytes)
}

func (sstableRead *SSTableRead) TryAcquire() bool {
	for {
		curRefCounter := sstableRead.RefCounter.Load()
		if curRefCounter <= 0 {
			return false
		}
		if sstableRead.RefCounter.CompareAndSwap(curRefCounter, curRefCounter+1) {
			return true
		}
	}
}

func (sstableRead *SSTableRead) Release() {
	if sstableRead.RefCounter.Add(-1) == 0 {
		sstableRead.CloseSST()
	}
}

func onSstOpenFileCacheEvict(ssTableRead *SSTableRead) {
	ssTableRead.Release()
}

func (sstableRead *SSTableRead) CloseSST() {
	err := sstableRead.SstFile.Close()
	if err != nil {
		slog.Error("error closing sst file for sstableRead ", "sstFile", sstableRead.SstFile.Name(), "err", err)
	}

}
