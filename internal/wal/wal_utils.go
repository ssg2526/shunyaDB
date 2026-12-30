package wal

import (
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	constants "github.com/ssg2526/shunyaDB/internal/common"
)

const (
	lsnSize         = 8
	timestampSize   = 8
	checksumSize    = 8
	lengthSize      = 4
	totalHeaderSize = lsnSize + lengthSize + checksumSize + timestampSize
)

func (wal *WAL) marshalWalEntry(commandDataBatch [][]byte) ([]byte, []constants.LsnType) {

	// is it possible to not use this make and use a sync.Pool with a bigger size
	totalBytes := 0
	for _, commandData := range commandDataBatch {
		totalBytes = totalBytes + totalHeaderSize + len(commandData)
	}
	marshalled := make([]byte, totalBytes)
	offset := 0
	assignedLsns := make([]constants.LsnType, len(commandDataBatch))
	for i, commandData := range commandDataBatch {
		latestLsn := atomic.AddUint64(&wal.lastLSN, 1)
		assignedLsns[i] = constants.LsnType(latestLsn)
		binary.LittleEndian.PutUint64(marshalled[offset:offset+lsnSize], latestLsn)
		offset += lsnSize
		binary.LittleEndian.PutUint64(marshalled[offset:offset+timestampSize], uint64(time.Now().UnixMilli()))
		offset += timestampSize
		binary.LittleEndian.PutUint64(marshalled[offset:offset+checksumSize], checksum(commandData))
		offset += checksumSize
		binary.LittleEndian.PutUint32(marshalled[offset:offset+lengthSize], uint32(len(commandData)))
		offset += lengthSize
		copy(marshalled[offset:offset+len(commandData)], commandData)
		offset += len(commandData)
	}

	return marshalled, assignedLsns
}

func UnmarshalWalEntry(byteDataWalEntry []byte) *WAL_Entry {

	dataLength := int32(binary.LittleEndian.Uint32(byteDataWalEntry[24:totalHeaderSize]))

	return &WAL_Entry{
		lsn:       binary.LittleEndian.Uint64(byteDataWalEntry[:8]),
		timestamp: int64(binary.LittleEndian.Uint64(byteDataWalEntry[8:16])),
		checksum:  binary.LittleEndian.Uint64(byteDataWalEntry[16:24]),
		length:    dataLength,
		data:      byteDataWalEntry[totalHeaderSize : totalHeaderSize+int(dataLength)],
	}
}

// readNextWalEntry reads one WAL entry sequentially from file, starting at
// its current offset. It returns (nil, nil) on a clean EOF or a torn/short
// trailing entry (the only place that's expected to happen is at the very
// end of the most recently written segment), so callers should treat a nil
// entry as "stop reading this segment," not as an error.
func readNextWalEntry(file *os.File) (*WAL_Entry, error) {
	header := make([]byte, totalHeaderSize)
	if _, err := io.ReadFull(file, header); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, nil
		}
		return nil, err
	}

	dataLength := binary.LittleEndian.Uint32(header[24:totalHeaderSize])
	full := make([]byte, totalHeaderSize+int(dataLength))
	copy(full, header)
	if _, err := io.ReadFull(file, full[totalHeaderSize:]); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, nil
		}
		return nil, err
	}

	walEntry := UnmarshalWalEntry(full)
	if checksum(walEntry.data) != walEntry.checksum {
		// corrupt/torn entry - stop reading this segment here, same as EOF
		return nil, nil
	}

	return walEntry, nil
}

func getCurrSegment(logDir string) (*os.File, uint64) {
	_, err := os.Stat(logDir)

	if os.IsNotExist(err) {
		err := os.MkdirAll(logDir, 0755)
		if err != nil {
			slog.Error("failed creating log dir", "err", err)
			panic(err)
		}
	}

	dirEntries, err := filepath.Glob(filepath.Join(logDir, segmentPrefix+"*"+segmentSuffix))
	if err != nil {
		panic(err)
	}
	if len(dirEntries) == 0 {
		filename := getNewSegmentName(0)
		file, err := os.OpenFile(filepath.Join(logDir, filename), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			slog.Error("failed opening new wal segment file", "filename", filename, "err", err)
		}
		return file, 0
	}

	filenames := make([]string, len(dirEntries))
	for i, name := range dirEntries {
		filenames[i] = filepath.Base(name)
	}

	sort.Slice(filenames, func(i int, j int) bool {
		return filenames[i] < filenames[j]
	})
	lastFileName := filenames[len(filenames)-1]
	lastFilePath := filepath.Join(logDir, lastFileName)
	lastLSN := getLastLogSequenceNumber(lastFilePath)
	file, err := os.OpenFile(lastFilePath, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		slog.Error("failed opening new wal segment file", "filename", lastFileName, "err", err)
	}

	return file, lastLSN
}

func getSegmentIndexFromFileName(filename string) int {
	currentSegmentIndex, err := strconv.Atoi(filename[len(segmentPrefix) : len(segmentPrefix)+16])
	if err != nil {
		panic(err)
	}
	return currentSegmentIndex
}

// parseSegmentStartLsn extracts the starting LSN encoded in a segment's
// filename (wal-<016d starting LSN>.log), as set by getNewSegmentName.
func parseSegmentStartLsn(filename string) (uint64, error) {
	return strconv.ParseUint(filename[len(segmentPrefix):len(segmentPrefix)+16], 10, 64)
}

func getLastLogSequenceNumber(path string) uint64 {
	file, err := os.Open(path)
	if err != nil {
		panic(err)
	}
	defer file.Close()

	lastLsn, err := parseSegmentStartLsn(filepath.Base(path))
	if err != nil {
		panic(err)
	}
	validEnd := int64(0)
	for {
		walEntry, err := readNextWalEntry(file)
		if err != nil {
			panic(err)
		}
		if walEntry == nil {
			break
		}
		lastLsn = walEntry.lsn
		if validEnd, err = file.Seek(0, io.SeekCurrent); err != nil {
			panic(err)
		}
	}

	if info, err := file.Stat(); err == nil && info.Size() > validEnd {
		if err := os.Truncate(path, validEnd); err != nil {
			panic(err)
		}
	}
	return lastLsn
}

func getNewSegmentName(currLsn constants.LsnType) string {
	return segmentPrefix + fmt.Sprintf("%016d", currLsn) + segmentSuffix
}

func checksum(data []byte) uint64 {
	return xxhash.Sum64(data)
}
