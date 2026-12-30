package wal

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/common"
)

const (
	segmentPrefix = "wal-"
	segmentSuffix = ".log"
)

type WAL struct {
	logDir            string
	currSegment       *os.File
	bufWriter         *bufio.Writer
	currSegmentOffset int
	writeBufSize      int
	shouldFsync       bool
	bufSyncTicker     *time.Ticker
	maxSegmentSize    int
	lastLSN           uint64
	mu                sync.Mutex
	ctx               context.Context
	cancel            context.CancelFunc
}

type WAL_Entry struct {
	lsn       uint64
	length    int32
	checksum  uint64
	timestamp int64
	data      []byte
}

func InitWal(maxFlushedLsn constants.LsnType) *WAL {
	slog.Info("wal directory", "waldir", config.ShunyaConfigs.WALDir)
	currSegmentFile, lastLSN := getCurrSegment(config.ShunyaConfigs.WALDir)
	bufWriter := bufio.NewWriterSize(currSegmentFile, config.ShunyaConfigs.WALWriteBufferSize)
	currSegmentOffset, err := currSegmentFile.Seek(0, io.SeekEnd)
	ctx, cancel := context.WithCancel(context.Background())
	if err != nil {
		slog.Error("curr segment seek failed", "err", err)
		panic("curr segment seek failed")
	}

	wal := &WAL{
		logDir:            config.ShunyaConfigs.WALDir,
		shouldFsync:       config.ShunyaConfigs.WALShouldFsync,
		bufSyncTicker:     time.NewTicker(time.Duration(config.ShunyaConfigs.WALBufSyncIntervalMillis) * time.Millisecond),
		maxSegmentSize:    config.ShunyaConfigs.WALMaxSegmentSize,
		currSegment:       currSegmentFile,
		currSegmentOffset: int(currSegmentOffset),
		bufWriter:         bufWriter,
		writeBufSize:      config.ShunyaConfigs.WALWriteBufferSize,
		lastLSN:           lastLSN,
		ctx:               ctx,
		cancel:            cancel,
	}

	if !wal.shouldFsync {
		go wal.syncWalBufferToDisk()
	}

	return wal
}

func (wal *WAL) LastLsn() constants.LsnType {
	return constants.LsnType(atomic.LoadUint64(&wal.lastLSN))
}

func (wal *WAL) AdvanceLsnTo(lsn constants.LsnType) {
	if uint64(lsn) > atomic.LoadUint64(&wal.lastLSN) {
		atomic.StoreUint64(&wal.lastLSN, uint64(lsn))
	}
}

func (wal *WAL) AppendToWal(commandDataBatch [][]byte) ([]constants.LsnType, error) {

	byteDataWalEntry, newLsns := wal.marshalWalEntry(commandDataBatch)

	if !wal.shouldFsync {
		wal.mu.Lock()
		defer wal.mu.Unlock()
	}

	if err := wal.rotateWalSegmentIfRequired(len(byteDataWalEntry), newLsns[len(newLsns)-1]); err != nil {
		return nil, err
	}
	if _, err := wal.bufWriter.Write(byteDataWalEntry); err != nil {
		slog.Error("failed writing to wal buffer", "err", err)
		return nil, err
	}
	if wal.shouldFsync {
		if err := wal.bufWriter.Flush(); err != nil {
			return nil, err
		}
		if err := wal.currSegment.Sync(); err != nil {
			return nil, err
		}
	}
	wal.currSegmentOffset += len(byteDataWalEntry)
	return newLsns, nil
}

func (wal *WAL) ReplayWal(sinceLsn constants.LsnType, apply func(lsn constants.LsnType, data []byte) error) error {
	dirEntries, err := os.ReadDir(wal.logDir)
	if err != nil {
		return err
	}

	var filenames []string
	for _, entry := range dirEntries {
		name := entry.Name()
		if strings.HasPrefix(name, segmentPrefix) && strings.HasSuffix(name, segmentSuffix) {
			filenames = append(filenames, name)
		}
	}

	startIdx := 0
	for i, filename := range filenames {
		startLsn, err := parseSegmentStartLsn(filename)
		if err != nil {
			return err
		}
		if constants.LsnType(startLsn) <= sinceLsn {
			startIdx = i
		} else {
			break
		}
	}

	for _, filename := range filenames[startIdx:] {
		if err := wal.replaySegment(filepath.Join(wal.logDir, filename), sinceLsn, apply); err != nil {
			return err
		}
	}
	return nil
}

func (wal *WAL) replaySegment(path string, sinceLsn constants.LsnType, apply func(lsn constants.LsnType, data []byte) error) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	for {
		walEntry, err := readNextWalEntry(file)
		if err != nil {
			return err
		}
		if walEntry == nil {
			return nil
		}

		if constants.LsnType(walEntry.lsn) > sinceLsn {
			if err := apply(constants.LsnType(walEntry.lsn), walEntry.data); err != nil {
				return err
			}
		}
	}
}

func (wal *WAL) rotateWalSegmentIfRequired(size int, newLsn constants.LsnType) error {
	if wal.maxSegmentSize-wal.currSegmentOffset < size {
		return wal.rotateWalSegment(newLsn)
	}
	return nil
}

func (wal *WAL) rotateWalSegment(newLsn constants.LsnType) error {
	if wal.bufWriter != nil {
		if err := wal.bufWriter.Flush(); err != nil {
			slog.Error("flush error:", "err", err)
			return err
		}
	}

	if wal.currSegment != nil {
		if errClose := wal.currSegment.Close(); errClose != nil {
			slog.Error("closing segment err", "err", errClose)
			return errClose
		}
	}

	newSegmentFile := getNewSegmentName(newLsn)
	file, err := os.OpenFile(filepath.Join(wal.logDir, newSegmentFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		slog.Error("open new segment file err", "err", err)
		return err
	}

	wal.bufWriter = bufio.NewWriterSize(file, config.ShunyaConfigs.WALWriteBufferSize)
	// wal.bufWriter.Reset(file) // could be another option
	wal.currSegment = file
	wal.currSegmentOffset = 0
	return nil
}

func (wal *WAL) DeleteFlushedWalSegments(lastFlushedLsn uint64) {
	_, err := os.Stat(wal.logDir)

	if os.IsNotExist(err) {
		err := os.MkdirAll(wal.logDir, 0755)
		if err != nil {
			slog.Error("failed creating dir", "err", err)
			panic(err)
		}
	}

	dirEntries, err := filepath.Glob(filepath.Join(wal.logDir, segmentPrefix+"*"+segmentSuffix))
	if err != nil {
		panic(err)
	}

	if len(dirEntries) == 0 {
		return
	}

	filenames := make([]string, len(dirEntries))
	for i, name := range dirEntries {
		filenames[i] = name
	}

	sort.Slice(filenames, func(i int, j int) bool {
		return filenames[i] < filenames[j]
	})

	for i := 1; i < len(filenames); i++ {
		if i == 0 {
			continue
		}

		currFileLsn, err := parseSegmentStartLsn(filepath.Base(filenames[i]))
		if err != nil {
			continue
		}

		if currFileLsn < lastFlushedLsn {
			err := os.Remove(filenames[i-1])
			if err != nil {
				// handle err
			}
		}
	}

}

func (wal *WAL) syncWalBufferToDisk() {
	for {
		select {
		case <-wal.bufSyncTicker.C:
			wal.mu.Lock()
			err := wal.bufWriter.Flush()
			wal.mu.Unlock()
			if err != nil {
				slog.Error("Error flushing wal buffer", "err", err)
			}
		case <-wal.ctx.Done():
			return
		}
	}
}

func (wal *WAL) Close() {
	wal.cancel()
	wal.mu.Lock()
	defer wal.mu.Unlock()
	wal.bufWriter.Flush()
	wal.currSegment.Sync()
	wal.currSegment.Close()
}
