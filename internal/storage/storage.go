package storage

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ssg2526/shunya/config"
	"github.com/ssg2526/shunya/internal/compaction"
	constants "github.com/ssg2526/shunya/internal/constants"
	"github.com/ssg2526/shunya/internal/iterator"
	"github.com/ssg2526/shunya/internal/memtable"
	"github.com/ssg2526/shunya/internal/sstable"
	"github.com/ssg2526/shunya/internal/wal"
)

type Storage struct {
	mu                    sync.Mutex
	mtQPtr                atomic.Pointer[[]memtable.Memtable]
	activeMem             memtable.Memtable
	flushQueue            chan memtable.Memtable
	idleFlushTicker       *time.Ticker
	wal                   *wal.WAL
	manifest              *Manifest
	cacheManager          *sstable.CacheManager
	picker                CompactionPicker
	compactionQPtr        atomic.Pointer[[]*compaction.Plan]
	compactionQueue       chan *compaction.Plan
	compactionCleanTicker *time.Ticker
	ctx                   context.Context
	cancel                context.CancelFunc
}

const (
	MEM_TABLE_FLUSH_SIZE = 417792 //67108864 //
)

func (storage *Storage) AppendToWal(commandData []byte) constants.LsnType {
	return storage.wal.AppendToWal(commandData)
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
		wal:                   wal.InitWal(),
		manifest:              manifest,
		cacheManager:          sstable.InitCacheManager(),
		compactionQueue:       make(chan *compaction.Plan, config.ShunyaConfigs.CompactionQueueSize),
		compactionCleanTicker: time.NewTicker(time.Duration(config.ShunyaConfigs.CompactionCleanIntervalMs) * time.Millisecond),
		picker:                picker,
		ctx:                   ctx,
		cancel:                cancel,
	}
	initialMtQ := []memtable.Memtable{memtableObj}
	storage.mtQPtr.Store(&initialMtQ)

	emptyCompactionQptr := []*compaction.Plan{}
	storage.compactionQPtr.Store(&emptyCompactionQptr)

	storage.StartFlushLoop()
	storage.StartCompactionLoop()
	go storage.StartIdleFlushWorker(time.Duration(config.ShunyaConfigs.IdleFlushIntervalMs) * time.Millisecond)
	go storage.StartCompactionCleanerWorker()

	if err := storage.RestoreData(); err != nil {
		return nil, err
	}

	return storage, nil
}

func (storage *Storage) RestoreData() error {
	return storage.wal.ReplayWal(storage.manifest.GetMaxLsn(), func(lsn constants.LsnType, data []byte) error {
		op, key, value := DecodeWalCommand(data)
		if op == constants.DelEntry {
			storage.Del(key, lsn)
		} else {
			storage.Put(key, value, lsn)
		}
		return nil
	})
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

func (storage *Storage) Get(key []byte, lsn constants.LsnType) []byte {
	data, lookupResult := storage.activeMem.Get(key, lsn)

	if lookupResult != constants.KeyNotFound {
		return data
	}

	curMtQ := *storage.mtQPtr.Load()
	for i := len(curMtQ) - 1; i >= 0; i-- {
		if curMtQ[i] != storage.activeMem {
			data, lookupResult = curMtQ[i].Get(key, lsn)
			if lookupResult != constants.KeyNotFound {
				return data
			}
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

			if sstIterator.Valid() {
				if sstIterator.Key().EntryType == constants.DelEntry {
					return nil
				}
				return sstIterator.Value()
			}
		}
	}

	return nil
}

func (storage *Storage) Range(startKey []byte, endKey []byte, limit int, lsnSnapshot constants.LsnType) constants.RangeResponse {
	manifestVersion := storage.manifest.AcquireRef()
	defer storage.manifest.ReleaseRef(manifestVersion)
	iteratorArraySize := 0
	for _, level := range manifestVersion.Levels {
		if len(level) > 0 {
			iteratorArraySize += len(level)
		}
	}

	curMtQ := *storage.mtQPtr.Load()
	iteratorArray := make([]iterator.Iterator, 0, len(curMtQ)+iteratorArraySize)

	for i := len(curMtQ) - 1; i >= 0; i-- {
		iteratorArray = append(iteratorArray, curMtQ[i].NewRawIterator())
	}

	for _, level := range manifestVersion.Levels {
		iteratorArray = storage.buildIteratorForKey(level, startKey, endKey, lsnSnapshot, iteratorArray)
	}

	vIt := iterator.NewVisibleIterator(iterator.NewMergeIterator(iteratorArray), lsnSnapshot)

	rangeData := make([]constants.RangeData, 0, 100)
	vIt.SeekGE(startKey)

	isValid := vIt.Valid()
	for isValid && len(rangeData) < min(limit, 100) {
		if endKey != nil && bytes.Compare(vIt.Key().Key, endKey) >= 0 {
			return constants.RangeResponse{
				Data:              rangeData,
				ContinuationToken: nil,
			}
		}
		rangeData = append(rangeData, constants.RangeData{Key: vIt.Key().Key, Value: vIt.Value()})
		vIt.Next()
		isValid = vIt.Valid()
	}

	if !isValid {
		return constants.RangeResponse{
			Data:              rangeData,
			ContinuationToken: nil,
		}
	}

	return constants.RangeResponse{
		Data:              rangeData,
		ContinuationToken: &constants.ContinuationToken{Key: vIt.Key().Key},
	}
}

// TODO: need to implememt soft throttling and hard throttling
func (storage *Storage) Put(key []byte, value []byte, lsn constants.LsnType) []byte {
	storage.mu.Lock()
	storage.checkMemTableForFreeze()
	defer storage.mu.Unlock()
	targetMem := storage.activeMem
	targetMem.Put(key, value, lsn, constants.PutEntry)
	return []byte("OK")
}

func (storage *Storage) Del(key []byte, lsn constants.LsnType) []byte {
	storage.mu.Lock()
	storage.checkMemTableForFreeze()
	defer storage.mu.Unlock()
	targetMem := storage.activeMem
	targetMem.Put(key, nil, lsn, constants.DelEntry)
	return []byte("OK")
}

func (storage *Storage) checkMemTableForFreeze() {
	if storage.activeMem.Size() > MEM_TABLE_FLUSH_SIZE {
		storage.activeMem.Freeze()
		memToflush := storage.activeMem
		storage.activeMem = storage.addMemTable()
		storage.mu.Unlock()
		storage.flushQueue <- memToflush
		storage.mu.Lock()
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
