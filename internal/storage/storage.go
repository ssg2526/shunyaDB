package storage

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ssg2526/shunyaDB/config"
	"github.com/ssg2526/shunyaDB/internal/compaction"
	constants "github.com/ssg2526/shunyaDB/internal/constants"
	"github.com/ssg2526/shunyaDB/internal/iterator"
	"github.com/ssg2526/shunyaDB/internal/memtable"
	"github.com/ssg2526/shunyaDB/internal/sstable"
	"github.com/ssg2526/shunyaDB/internal/wal"
)

type Storage struct {
	mu sync.Mutex
	// rotateMu is held from freezing a memtable until it is in flushQueue, so
	// memtables are queued in the order they were frozen. Lock it before mu,
	// never while holding mu: the flush loop needs mu to drain the queue.
	rotateMu              sync.Mutex
	bg                    sync.WaitGroup
	mtQPtr                atomic.Pointer[[]memtable.Memtable]
	activeMem             memtable.Memtable
	flushQueue            chan memtable.Memtable
	idleFlushTicker       *time.Ticker
	wal                   *wal.WAL
	delOldWalSegTicker    *time.Ticker
	manifest              *Manifest
	visibleLsn            atomic.Uint64
	writeCoordinator      *WriteCooridinator
	cacheManager          *sstable.CacheManager
	picker                CompactionPicker
	compactionQPtr        atomic.Pointer[[]*compaction.Plan]
	compactionQueue       chan *compaction.Plan
	compactionCleanTicker *time.Ticker
	dataDir               string
	memtableFlushSize     int
	ctx                   context.Context
	cancel                context.CancelFunc
}

type writeReq struct {
	op    constants.EntryType
	key   []byte
	value []byte
	done  chan error
}

func (storage *Storage) appendToWal(commandsData [][]byte) ([]constants.LsnType, error) {
	return storage.wal.AppendToWal(commandsData)
}

func InitStorage() (*Storage, error) {
	var memtableObj memtable.Memtable

	switch config.ShunyaConfigs.MemTableType {
	case "skiplist":
		memtableObj = memtable.NewMemtable(memtable.SKIPLIST)
	default:
		memtableObj = memtable.NewMemtable(memtable.SKIPLIST)
	}

	var picker CompactionPicker

	switch config.ShunyaConfigs.CompactionStrategy {
	case "level":
		p, err := newPicker(constants.Level)
		if err != nil {
			return nil, err
		}
		picker = p
	default:
		p, err := newPicker(constants.Level)
		if err != nil {
			return nil, err
		}
		picker = p
	}

	manifest, err := InitManifest()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	storage := &Storage{
		activeMem:             memtableObj,
		flushQueue:            make(chan memtable.Memtable, config.ShunyaConfigs.FlushQueueSize),
		idleFlushTicker:       time.NewTicker(time.Duration(config.ShunyaConfigs.IdleFlushIntervalMs) * time.Millisecond),
		wal:                   wal.InitWal(manifest.maxLsn),
		delOldWalSegTicker:    time.NewTicker(time.Duration(config.ShunyaConfigs.WALRmOldSegmentIntervalMs) * time.Millisecond),
		manifest:              manifest,
		cacheManager:          sstable.InitCacheManager(),
		compactionQueue:       make(chan *compaction.Plan, config.ShunyaConfigs.CompactionQueueSize),
		compactionCleanTicker: time.NewTicker(time.Duration(config.ShunyaConfigs.CompactionCleanIntervalMs) * time.Millisecond),
		dataDir:               config.ShunyaConfigs.DataDir,
		memtableFlushSize:     config.ShunyaConfigs.MemTableFlushSizeByte,
		picker:                picker,
		ctx:                   ctx,
		cancel:                cancel,
	}
	initialMtQ := []memtable.Memtable{memtableObj}
	storage.mtQPtr.Store(&initialMtQ)
	idleFlusIntervalMs := config.ShunyaConfigs.IdleFlushIntervalMs

	emptyCompactionQptr := []*compaction.Plan{}
	storage.compactionQPtr.Store(&emptyCompactionQptr)

	storage.writeCoordinator = InitCoordinator(storage)

	storage.bg.Go(storage.StartFlushLoop)
	storage.bg.Go(storage.StartCompactionLoop)
	storage.bg.Go(func() {
		storage.StartIdleFlushWorker(time.Duration(idleFlusIntervalMs) * time.Millisecond)
	})
	storage.bg.Go(storage.StartCompactionCleanerWorker)

	if err := storage.RestoreData(); err != nil {
		return nil, err
	}
	storage.bg.Go(storage.StartRmOldWalSegFileTimer)

	return storage, nil
}

func (storage *Storage) RestoreData() error {
	err := storage.wal.ReplayWal(storage.manifest.maxLsn, func(lsn constants.LsnType, data []byte) error {
		op, key, value := DecodeWalCommand(data)
		storage.applyToMemtable(op, key, value, lsn)
		return nil
	})
	if err != nil {
		return err
	}

	// This is done to ensure in case last wal segments also gets deleted as it is flushed and no new writes come
	lastLsn := max(storage.wal.LastLsn(), storage.manifest.maxLsn)
	storage.wal.AdvanceLsnTo(lastLsn)
	storage.visibleLsn.Store(uint64(lastLsn))
	return nil
}

func (storage *Storage) StartRmOldWalSegFileTimer() {
	for {
		select {
		case <-storage.delOldWalSegTicker.C:
			storage.manifest.appendMu.Lock()
			maxLsn := storage.manifest.maxLsn
			storage.manifest.appendMu.Unlock()
			storage.wal.DeleteFlushedWalSegments(uint64(maxLsn))

		case <-storage.ctx.Done():
			return
		}
	}
}

func (storage *Storage) addMemTable() memtable.Memtable {
	var memtableObj memtable.Memtable

	switch config.ShunyaConfigs.MemTableType {
	case "skiplist":
		memtableObj = memtable.NewMemtable(memtable.SKIPLIST)
	default:
		memtableObj = memtable.NewMemtable(memtable.SKIPLIST)
	}
	oldMtQ := *storage.mtQPtr.Load()
	newMtQ := append(slices.Clone(oldMtQ), memtableObj)
	storage.mtQPtr.Store(&newMtQ)
	return memtableObj
}

func (storage *Storage) Get(key []byte) ([]byte, error) {
	lsn := constants.LsnType(storage.visibleLsn.Load())
	curMtQ := *storage.mtQPtr.Load()
	for i := len(curMtQ) - 1; i >= 0; i-- {
		data, lookupResult := curMtQ[i].Get(key, lsn)
		if lookupResult != constants.KeyNotFound {
			return data, nil
		}
	}

	version := storage.manifest.AcquireRef()
	defer storage.manifest.ReleaseRef(version)

	for lvl, level := range version.Levels {
		for i := range level {
			sstMeta := level[i]
			if lvl == 0 {
				sstMeta = level[len(level)-1-i]
			}
			if bytes.Compare(key, sstMeta.MinKey) < 0 || bytes.Compare(key, sstMeta.MaxKey) > 0 || sstMeta.MinLsn > lsn {
				continue
			}

			sstIterator := sstable.NewIterator(storage.ctx, sstMeta.SstFileNum, storage.cacheManager, constants.Point)
			defer sstIterator.Close()

			sstIterator.SeekGE(key, lsn)

			if sstIterator.Error() != nil {
				return nil, sstIterator.Error()
			}

			if sstIterator.Valid() {
				if sstIterator.Key().EntryType == constants.DelEntry {
					return nil, nil
				}
				return sstIterator.Value(), nil
			}
		}
	}

	return nil, nil
}

func (storage *Storage) Range(startKey []byte, endKey []byte, limit int) constants.RangeResponse {
	lsnSnapshot := constants.LsnType(storage.visibleLsn.Load())

	curMtQ := *storage.mtQPtr.Load()
	manifestVersion := storage.manifest.AcquireRef()
	defer storage.manifest.ReleaseRef(manifestVersion)
	iteratorArraySize := 0
	for _, level := range manifestVersion.Levels {
		if len(level) > 0 {
			iteratorArraySize += len(level)
		}
	}

	iteratorArray := make([]iterator.Iterator, 0, len(curMtQ)+iteratorArraySize)

	for i := len(curMtQ) - 1; i >= 0; i-- {
		iteratorArray = append(iteratorArray, curMtQ[i].NewRawIterator())
	}

	for _, level := range manifestVersion.Levels {
		iteratorArray = storage.buildIteratorForKey(level, startKey, endKey, lsnSnapshot, iteratorArray)
	}

	vIt := iterator.NewVisibleIterator(iterator.NewMergeIterator(iteratorArray), lsnSnapshot)
	defer vIt.Close()

	rangeData := make([]constants.RangeData, 0, 100)
	vIt.SeekGE(startKey)

	if vIt.Error() != nil {
		return constants.RangeResponse{
			Data:              rangeData,
			ContinuationToken: nil,
			Err:               vIt.Error(),
		}
	}
	isValid := vIt.Valid()
	for isValid && len(rangeData) < min(limit, 100) {
		if endKey != nil && bytes.Compare(vIt.Key().Key, endKey) >= 0 {
			return constants.RangeResponse{
				Data:              rangeData,
				ContinuationToken: nil,
				Err:               vIt.Error(),
			}
		}
		rangeData = append(rangeData, constants.RangeData{Key: vIt.Key().Key, Value: vIt.Value()})
		vIt.Next()
		if vIt.Error() != nil {
			return constants.RangeResponse{
				Data:              rangeData,
				ContinuationToken: nil,
				Err:               vIt.Error(),
			}
		}
		isValid = vIt.Valid()
	}

	if !isValid {
		return constants.RangeResponse{
			Data:              rangeData,
			ContinuationToken: nil,
			Err:               vIt.Error(),
		}
	}

	return constants.RangeResponse{
		Data:              rangeData,
		ContinuationToken: &constants.ContinuationToken{Key: vIt.Key().Key},
		Err:               nil,
	}
}

func (storage *Storage) Put(key []byte, value []byte) error {
	req := &writeReq{op: constants.PutEntry, key: key, value: value, done: make(chan error, 1)}
	select {
	case <-storage.ctx.Done():
		return errors.New("Engine Closed, not accepting writes")
	case storage.writeCoordinator.reqQ <- req:
		select {
		case <-storage.ctx.Done():
			return errors.New("Engine Closed, outcome is unknown")
		case res := <-req.done:
			return res
		}

	}
}

func (storage *Storage) Del(key []byte) error {
	req := &writeReq{op: constants.DelEntry, key: key, value: nil, done: make(chan error, 1)}
	select {
	case <-storage.ctx.Done():
		return errors.New("Engine Closed, not accepting writes")
	case storage.writeCoordinator.reqQ <- req:
		select {
		case <-storage.ctx.Done():
			return errors.New("Engine Closed, outcome is unknown")
		case res := <-req.done:
			return res
		}
	}
}

func (storage *Storage) applyToMemtable(op constants.EntryType, key, value []byte, lsn constants.LsnType) {
	storage.rotateMemTableIf(func(active memtable.Memtable) bool {
		return active.Size() > storage.memtableFlushSize
	})
	storage.mu.Lock()
	defer storage.mu.Unlock()
	if op == constants.DelEntry {
		storage.activeMem.Put(key, value, lsn, constants.DelEntry)
	} else if op == constants.PutEntry {
		storage.activeMem.Put(key, value, lsn, constants.PutEntry)
	}

}

// rotateMemTableIf freezes the active memtable and queues it for flushing if
// shouldFreeze, called with mu held, says so. It blocks while the flush queue is full.
//
// Flushing a newer memtable before an older one would move the manifest's flushed
// LSN past writes that are only in the WAL, and put L0 files in the wrong order.
func (storage *Storage) rotateMemTableIf(shouldFreeze func(active memtable.Memtable) bool) {
	storage.rotateMu.Lock()
	defer storage.rotateMu.Unlock()

	// Once one memtable has been left unqueued because of shutdown, no later one
	// may be queued either. The WAL replays them all on the next start.
	if storage.ctx.Err() != nil {
		return
	}

	storage.mu.Lock()
	if !shouldFreeze(storage.activeMem) {
		storage.mu.Unlock()
		return
	}
	storage.activeMem.Freeze()
	memToFlush := storage.activeMem
	storage.activeMem = storage.addMemTable()
	storage.mu.Unlock()

	select {
	case <-storage.ctx.Done():
	case storage.flushQueue <- memToFlush:
	}
}

func (storage *Storage) buildIteratorForKey(level []sstable.SSTableMeta, startKey []byte, endKey []byte, lsn constants.LsnType, iterArr []iterator.Iterator) []iterator.Iterator {
	for _, sstMeta := range level {
		if bytes.Compare(startKey, sstMeta.MaxKey) > 0 {
			continue
		}
		if endKey != nil && bytes.Compare(endKey, sstMeta.MinKey) < 0 {
			continue
		}
		if lsn < sstMeta.MinLsn {
			continue
		}

		iterArr = append(iterArr, sstable.NewIterator(storage.ctx, sstMeta.SstFileNum, storage.cacheManager, constants.Range))
	}
	return iterArr
}

func (storage *Storage) Close() {
	storage.cancel()
	storage.bg.Wait()
	storage.wal.Close()
	storage.manifest.Close()
}
