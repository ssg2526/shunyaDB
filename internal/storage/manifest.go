package storage

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/sstable"

	"github.com/ssg2526/shunyaDB/config"
)

const (
	MANIFEST_FILE_SUFFIX = "MANIFEST"
	CURRENT_POINTER_FILE = "CURRENT"

	MANIFEST_OP_COUNT_SIZE       = 2
	MANIFEST_ENTRY_BYTES_SIZE    = 4
	MANIFEST_KEY_LEN_SIZE        = 4
	MANIFEST_FILE_NUM_SIZE       = 8
	MANIFEST_SST_FILE_SIZE       = 8
	MANIFEST_ENTRY_TYPE_SIZE     = 1
	MANIFEST_LEVEL_SIZE          = 4
	MANIFEST_LSN_SIZE            = 8
	MANIFEST_CHECKSUM_SIZE       = 8
	MANIFEST_MAX_LSN_SIZE        = 8
	MANIFEST_RECORD_SIZE_WO_KEYS = MANIFEST_FILE_NUM_SIZE + MANIFEST_SST_FILE_SIZE + MANIFEST_ENTRY_TYPE_SIZE + MANIFEST_LEVEL_SIZE + 2*MANIFEST_LSN_SIZE + 2*MANIFEST_KEY_LEN_SIZE
)

var manifestCrc64Table = crc64.MakeTable(crc64.ISO)

// errManifestBroken means a failed append may have left bytes in the manifest
// that could not be removed. Nothing more is appended until a restart, and SSTs
// the failed record names must be kept in case the record survived.
var errManifestBroken = errors.New("manifest unusable after failed append")

// logFile is what the manifest needs from its file.
type logFile interface {
	io.ReadWriteSeeker
	io.Closer
	Sync() error
	Stat() (os.FileInfo, error)
	Truncate(size int64) error
}

type Manifest struct {
	appendMu       sync.Mutex
	versionMu      sync.Mutex
	manifestFile   logFile
	broken         error // set once; guarded by appendMu
	bufWriter      *bufio.Writer
	fileNum        uint64
	size           int
	currentVersion *Version
	versionHead    *Version
	maxSStFileNum  uint64
	maxLsn         constants.LsnType
}

type ManifestOp struct {
	minKey     []byte
	maxKey     []byte
	sstFileNum uint64
	sstSize    uint64
	entryType  constants.EntryType
	level      uint32
	minLsn     constants.LsnType
	maxLsn     constants.LsnType
}

type Version struct {
	Levels           [][]sstable.SSTableMeta
	Next             *Version
	staleSstFileList []uint64
	refCounter       atomic.Int32
}

type ManifestEntry struct {
	manifestOps []ManifestOp
	maxLsn      constants.LsnType
}

func InitManifest() (*Manifest, error) {

	manifestFile, fileNum, size := getCurrentManifest(config.ShunyaConfigs.ManifestDir)
	bufWriter := bufio.NewWriterSize(manifestFile, config.ShunyaConfigs.ManifestWriteBufferSize)

	manifest := &Manifest{
		manifestFile: manifestFile,
		bufWriter:    bufWriter,
		fileNum:      fileNum,
		size:         size,
	}

	currentVersion, maxLsn, err := manifest.ReplayManifestFile()
	if err != nil {
		return nil, err
	}
	manifest.currentVersion = currentVersion
	manifest.maxLsn = maxLsn
	manifest.versionHead = &Version{Next: currentVersion}

	return manifest, nil
}

func (manifest *Manifest) MarshalManifestEntry(manifestEntry *ManifestEntry) []byte {

	totalKeyLengths := 0
	for _, manifestOp := range manifestEntry.manifestOps {
		totalKeyLengths += len(manifestOp.minKey) + len(manifestOp.maxKey)
	}
	opCount := len(manifestEntry.manifestOps)
	opsSize := opCount*MANIFEST_RECORD_SIZE_WO_KEYS + totalKeyLengths

	remainingSize := MANIFEST_OP_COUNT_SIZE + opsSize + MANIFEST_MAX_LSN_SIZE + MANIFEST_CHECKSUM_SIZE
	totalSize := MANIFEST_ENTRY_BYTES_SIZE + remainingSize

	marshalled := make([]byte, totalSize)

	offset := 0
	binary.LittleEndian.PutUint32(marshalled[offset:], uint32(remainingSize))
	offset += MANIFEST_ENTRY_BYTES_SIZE

	binary.LittleEndian.PutUint16(marshalled[offset:], uint16(opCount))
	offset += MANIFEST_OP_COUNT_SIZE

	for _, manifestOp := range manifestEntry.manifestOps {
		minKeyLen := len(manifestOp.minKey)
		maxKeyLen := len(manifestOp.maxKey)

		binary.LittleEndian.PutUint32(marshalled[offset:], uint32(minKeyLen))
		offset += MANIFEST_KEY_LEN_SIZE
		copy(marshalled[offset:], manifestOp.minKey)
		offset += minKeyLen

		binary.LittleEndian.PutUint32(marshalled[offset:], uint32(maxKeyLen))
		offset += MANIFEST_KEY_LEN_SIZE
		copy(marshalled[offset:], manifestOp.maxKey)
		offset += maxKeyLen

		binary.LittleEndian.PutUint64(marshalled[offset:], manifestOp.sstFileNum)
		offset += MANIFEST_FILE_NUM_SIZE

		binary.LittleEndian.PutUint64(marshalled[offset:], uint64(manifestOp.sstSize))
		offset += MANIFEST_SST_FILE_SIZE

		marshalled[offset] = byte(manifestOp.entryType)
		offset += MANIFEST_ENTRY_TYPE_SIZE

		binary.LittleEndian.PutUint32(marshalled[offset:], manifestOp.level)
		offset += MANIFEST_LEVEL_SIZE

		binary.LittleEndian.PutUint64(marshalled[offset:], uint64(manifestOp.minLsn))
		offset += MANIFEST_LSN_SIZE

		binary.LittleEndian.PutUint64(marshalled[offset:], uint64(manifestOp.maxLsn))
		offset += MANIFEST_LSN_SIZE
	}

	// manifest.maxLsn itself moves only once the entry is durable
	binary.LittleEndian.PutUint64(marshalled[offset:], uint64(max(manifest.maxLsn, manifestEntry.maxLsn)))
	offset += MANIFEST_MAX_LSN_SIZE
	checksum := crc64.Checksum(marshalled[MANIFEST_ENTRY_BYTES_SIZE:offset], manifestCrc64Table)
	binary.LittleEndian.PutUint64(marshalled[offset:], checksum)
	return marshalled
}

func (manifest *Manifest) UnMarshalManifestEntry(marshalEntryBytes []byte) (manifestEntry *ManifestEntry) {
	offset := 0

	opCount := binary.LittleEndian.Uint16(marshalEntryBytes[offset:])
	offset += MANIFEST_OP_COUNT_SIZE

	manifestOps := make([]ManifestOp, 0, opCount)

	for i := uint16(0); i < opCount; i++ {
		minKeyLen := binary.LittleEndian.Uint32(marshalEntryBytes[offset:])
		offset += MANIFEST_KEY_LEN_SIZE
		minKey := marshalEntryBytes[offset : offset+int(minKeyLen)]
		offset += int(minKeyLen)

		maxKeyLen := binary.LittleEndian.Uint32(marshalEntryBytes[offset:])
		offset += MANIFEST_KEY_LEN_SIZE
		maxKey := marshalEntryBytes[offset : offset+int(maxKeyLen)]
		offset += int(maxKeyLen)

		sstFileNum := binary.LittleEndian.Uint64(marshalEntryBytes[offset:])
		offset += MANIFEST_FILE_NUM_SIZE

		sstSize := binary.LittleEndian.Uint64(marshalEntryBytes[offset:])
		offset += MANIFEST_SST_FILE_SIZE

		entryType := constants.EntryType(marshalEntryBytes[offset])
		offset += MANIFEST_ENTRY_TYPE_SIZE

		level := binary.LittleEndian.Uint32(marshalEntryBytes[offset:])
		offset += MANIFEST_LEVEL_SIZE

		minLsn := constants.LsnType(binary.LittleEndian.Uint64(marshalEntryBytes[offset:]))
		offset += MANIFEST_LSN_SIZE

		maxLsn := constants.LsnType(binary.LittleEndian.Uint64(marshalEntryBytes[offset:]))
		offset += MANIFEST_LSN_SIZE

		manifestOps = append(manifestOps, ManifestOp{
			minKey:     minKey,
			maxKey:     maxKey,
			sstFileNum: sstFileNum,
			sstSize:    sstSize,
			entryType:  entryType,
			level:      level,
			minLsn:     minLsn,
			maxLsn:     maxLsn,
		})
	}

	maxLsn := constants.LsnType(binary.LittleEndian.Uint64(marshalEntryBytes[offset:]))
	offset += MANIFEST_MAX_LSN_SIZE

	return &ManifestEntry{
		manifestOps: manifestOps,
		maxLsn:      maxLsn,
	}
}

func (manifest *Manifest) AppendToManifest(manifestEntry *ManifestEntry) error {
	manifest.appendMu.Lock()
	defer manifest.appendMu.Unlock()
	if manifest.broken != nil {
		return manifest.broken
	}
	if err := manifest.writeDurably(manifest.MarshalManifestEntry(manifestEntry)); err != nil {
		return err
	}
	// DeleteFlushedWalSegments trusts this, so it must never run ahead of disk
	manifest.maxLsn = max(manifest.maxLsn, manifestEntry.maxLsn)

	oldLevels := manifest.currentVersion.Levels
	newLevels := make([][]sstable.SSTableMeta, len(oldLevels))
	copy(newLevels, oldLevels)

	touched := make(map[int]bool)
	staleFiles := make([]uint64, 0)

	for _, manifestOp := range manifestEntry.manifestOps {
		level := int(manifestOp.level)
		if !touched[level] {
			newLevels[level] = append([]sstable.SSTableMeta(nil), oldLevels[level]...)
			touched[level] = true
		}

		if manifestOp.entryType == constants.DelEntry {
			staleFiles = append(staleFiles, manifestOp.sstFileNum)
			for i, sstMeta := range newLevels[level] {
				if sstMeta.SstFileNum == manifestOp.sstFileNum {
					newLevels[level] = append(newLevels[level][:i], newLevels[level][i+1:]...)
					break
				}
			}
		} else {
			newLevels[level] = append(newLevels[level], sstable.SSTableMeta{
				MinKey:     manifestOp.minKey,
				MaxKey:     manifestOp.maxKey,
				SstFileNum: manifestOp.sstFileNum,
				SstSize:    manifestOp.sstSize,
				MinLsn:     manifestOp.minLsn,
				MaxLsn:     manifestOp.maxLsn,
			})
		}
	}

	newVersion := &Version{
		Levels: newLevels,
	}

	manifest.versionMu.Lock()
	manifest.currentVersion.staleSstFileList = staleFiles
	manifest.currentVersion.Next = newVersion
	manifest.currentVersion = newVersion
	manifest.versionMu.Unlock()

	return nil
}

// writeDurably appends record and syncs it. On failure the file is cut back to
// its previous length, so that a later record does not follow a partial one.
// The caller holds appendMu.
func (manifest *Manifest) writeDurably(record []byte) error {
	info, err := manifest.manifestFile.Stat()
	if err != nil {
		return fmt.Errorf("stat manifest: %w", err)
	}

	_, err = manifest.bufWriter.Write(record)
	if err == nil {
		err = manifest.bufWriter.Flush()
	}
	if err == nil {
		err = manifest.manifestFile.Sync()
	}
	if err == nil {
		return nil
	}
	err = fmt.Errorf("append to manifest: %w", err)

	// drops buffered bytes and clears the writer's sticky error
	manifest.bufWriter.Reset(manifest.manifestFile)
	rollbackErr := manifest.manifestFile.Truncate(info.Size())
	if rollbackErr == nil {
		rollbackErr = manifest.manifestFile.Sync()
	}
	if rollbackErr != nil {
		manifest.broken = fmt.Errorf("%w: %w (rollback: %w)", errManifestBroken, err, rollbackErr)
		return manifest.broken
	}
	return err
}

func (manifest *Manifest) ReplayManifestFile() (*Version, constants.LsnType, error) {
	maxSStFileNum := uint64(0)
	if _, err := manifest.manifestFile.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}

	live := make(map[uint64]ManifestOp)
	maxLsn := constants.LsnType(0)

	for {
		manifestEntry, err := manifest.ReadNextManifestEntry(manifest.manifestFile)
		if err != nil {
			return nil, 0, err
		}
		if manifestEntry == nil {
			break
		}

		maxLsn = max(maxLsn, manifestEntry.maxLsn)

		for _, manifestOp := range manifestEntry.manifestOps {

			if manifestOp.entryType == constants.DelEntry {
				delete(live, manifestOp.sstFileNum)
			} else {
				live[manifestOp.sstFileNum] = manifestOp
				if manifestOp.sstFileNum > maxSStFileNum {
					maxSStFileNum = manifestOp.sstFileNum
				}
			}
		}
	}

	levels := make([][]sstable.SSTableMeta, config.ShunyaConfigs.MaxSSTLevel)
	for _, manifestOp := range live {
		levels[manifestOp.level] = append(levels[manifestOp.level], sstable.SSTableMeta{
			MinKey:     manifestOp.minKey,
			MaxKey:     manifestOp.maxKey,
			SstFileNum: manifestOp.sstFileNum,
			SstSize:    manifestOp.sstSize,
			MinLsn:     manifestOp.minLsn,
			MaxLsn:     manifestOp.maxLsn,
		})
	}

	for _, level := range levels {
		sort.Slice(level, func(i, j int) bool {
			return level[i].SstFileNum < level[j].SstFileNum
		})
	}
	manifest.maxSStFileNum = maxSStFileNum

	cleanupStaleSst(levels)

	return &Version{
		Levels: levels,
	}, maxLsn, nil
}

func (manifest *Manifest) ReadNextManifestEntry(manifestFile io.Reader) (*ManifestEntry, error) {
	readBuff := make([]byte, MANIFEST_ENTRY_BYTES_SIZE)
	_, err := io.ReadFull(manifestFile, readBuff)
	if err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, nil
		}
		return nil, err
	}
	entrySize := binary.LittleEndian.Uint32(readBuff)

	entryByteBuf := make([]byte, entrySize)
	_, err = io.ReadFull(manifestFile, entryByteBuf)
	if err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, nil
		}
		return nil, err
	}
	return manifest.UnMarshalManifestEntry(entryByteBuf), nil
}

func getCurrentManifest(manifestDir string) (*os.File, uint64, int) {

	if _, err := os.Stat(filepath.Join(manifestDir, CURRENT_POINTER_FILE)); errors.Is(err, os.ErrNotExist) {
		fileNum := uint64(1)
		manFilename := fmt.Sprintf("%016d", fileNum) + "_" + MANIFEST_FILE_SUFFIX
		manifestFile, err := os.OpenFile(filepath.Join(manifestDir, manFilename), os.O_APPEND|os.O_CREATE|os.O_RDWR, 0644)
		if err != nil {
			slog.Error("open new manifest file err", "err", err)
		}
		fileNumBytes := make([]byte, 8)
		binary.LittleEndian.PutUint64(fileNumBytes, fileNum)
		currfile_err := os.WriteFile(filepath.Join(manifestDir, CURRENT_POINTER_FILE), fileNumBytes, 0644)
		if currfile_err != nil {
			slog.Error("open new man curret pointer file err", "err", currfile_err)
		}
		return manifestFile, fileNum, 0
	}
	manifestNum, err := getCurrentManifestNumFromCurrent(manifestDir)
	manFileName := fmt.Sprintf("%016d", manifestNum) + "_" + MANIFEST_FILE_SUFFIX
	manifestFile, err := os.OpenFile(filepath.Join(manifestDir, manFileName), os.O_APPEND|os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		slog.Error("open new manifest file err", "err", err)
	}
	info, _ := manifestFile.Stat()
	return manifestFile, manifestNum, int(info.Size())

}

func getCurrentManifestNumFromCurrent(manifestDir string) (uint64, error) {
	currPtrFilename := filepath.Join(manifestDir, CURRENT_POINTER_FILE)

	if _, err := os.Stat(currPtrFilename); errors.Is(err, os.ErrNotExist) {
		slog.Error("Curr Pointer File does not exist", "filename", currPtrFilename, "err", err)
		return 0, err
	} else if err != nil {
		slog.Error("Error checking file", "err", err)
		return 0, err
	}
	manFileNumStr, err := os.ReadFile(currPtrFilename)
	if err != nil {
		slog.Error("Curr Pointer File read error", "filename", manFileNumStr, "err", err)
	}

	return binary.LittleEndian.Uint64(manFileNumStr), nil
}

func (manifest *Manifest) AcquireRef() *Version {
	manifest.versionMu.Lock()
	version := manifest.currentVersion
	version.refCounter.Add(1)
	manifest.versionMu.Unlock()
	return version
}

func (manifest *Manifest) ReleaseRef(version *Version) {
	version.refCounter.Add(-1)
}

func updateCurrentPtrFileAtomically(dataDir string, currentManifestFileNum uint64) error {
	tmpPtrFilename := filepath.Join(dataDir, CURRENT_POINTER_FILE+".tmp")
	currPtrFileName := filepath.Join(dataDir, CURRENT_POINTER_FILE)

	tmpPtrFile, err := os.OpenFile(tmpPtrFilename, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}

	fileNumBytes := make([]byte, 8)
	binary.LittleEndian.PutUint64(fileNumBytes, currentManifestFileNum)
	if _, err := tmpPtrFile.Write(fileNumBytes); err != nil {
		tmpPtrFile.Close()
		return err
	}

	if err := tmpPtrFile.Sync(); err != nil {
		tmpPtrFile.Close()
		return err
	}

	if err := tmpPtrFile.Close(); err != nil {
		return err
	}

	return os.Rename(tmpPtrFilename, currPtrFileName)
}

func cleanupStaleSst(levels [][]sstable.SSTableMeta) {
	sstmap := make(map[uint64]struct{})
	for _, level := range levels {
		for _, sstMeta := range level {
			sstmap[sstMeta.SstFileNum] = struct{}{}
		}
	}

	entries, err := os.ReadDir(path.Join(config.ShunyaConfigs.DataDir))
	if err != nil {

	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		filename := strings.Split(entry.Name(), ".")
		fileStrName := filename[0]

		if len(filename) > 1 && filename[1] == "sst" {
			fileNum, err := strconv.ParseUint(fileStrName, 10, 64)
			if err != nil {

			}
			if _, ok := sstmap[fileNum]; !ok {
				err := os.Remove(path.Join(config.ShunyaConfigs.DataDir, entry.Name()))
				if err != nil {

				}
			}
		}
	}
}

func (manifest *Manifest) Close() {
	manifest.bufWriter.Flush()
	manifest.manifestFile.Sync()
	manifest.manifestFile.Close()
}
