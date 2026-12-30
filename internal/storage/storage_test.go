package storage

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/common"
)

func testConfig(t *testing.T) {
	dir := t.TempDir()
	config.ShunyaConfigs = &config.ShunyaDBConfig{
		WALDir:                   filepath.Join(dir, "wal"),
		DataDir:                  filepath.Join(dir, "data"),
		ManifestDir:              filepath.Join(dir, "manifest"),
		WALShouldFsync:           false,
		WALBufSyncIntervalMillis: 1000,
		WALMaxSegmentSize:        1 << 20,
		WALWriteBufferSize:       1 << 16,
		MemTableType:             "skiplist",
		SSTWriteBufferSize:       1 << 16,
		FlushQueueSize:           10,
		CompactionQueueSize:      10,
		IdleFlushIntervalMs:      60_000,
		ManifestWriteBufferSize:  4096,
		MaxSSTLevel:              10,
		OpenSstLRUSize:           100,
		BlockCacheSizeByte:       8 << 20,
		SSTIndexCacheSizeByte:    1 << 20,
		// deliberately tiny so every test keeps crossing file, block and level boundaries:
		// ~one data block per SST, L1 limit 8 KB, each level 4x the previous
		CompactionStrategy:           "level",
		CompactionCleanIntervalMs:    5,
		WALRmOldSegmentIntervalMs:    10,
		MemTableFlushSizeByte:        417792,
		MaxWriteBatchProcessingCount: 1024,
		MaxWriteBatchProcessingBytes: 1 << 20,
		L0FileThreshold:              2,
		LnSizeThresholdMultiplier:    4,
		SSTableFlushThresholdByte:    4 << 10,
	}

	for _, d := range []string{config.ShunyaConfigs.WALDir, config.ShunyaConfigs.DataDir, config.ShunyaConfigs.ManifestDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

}

// put and del write through the public API and return the visible LSN afterwards: at
// or above the write's own LSN, and exactly it when no other writer is running.
func put(s *Storage, k, v []byte) constants.LsnType {
	if err := s.Put(k, v); err != nil {
		panic(err)
	}
	return constants.LsnType(s.visibleLsn.Load())
}

// get reads k and fails the test on a read error; only for the test goroutine.
func get(t *testing.T, s *Storage, k []byte) []byte {
	t.Helper()
	v, err := s.Get(k)
	if err != nil {
		t.Fatalf("Get(%q): %v", k, err)
	}
	return v
}

func del(s *Storage, k []byte) constants.LsnType {
	if err := s.Del(k); err != nil {
		panic(err)
	}
	return constants.LsnType(s.visibleLsn.Load())
}

// newTestStorage starts a storage on a fresh temp directory with the real picker.
func newTestStorage(t *testing.T) *Storage {
	t.Helper()
	return newTestStorageWith(t, nil)
}

// newTestStorageWith lets a test adjust the config before the storage starts.
func newTestStorageWith(t *testing.T, adjust func(c *config.ShunyaDBConfig)) *Storage {
	t.Helper()
	testConfig(t)
	if adjust != nil {
		adjust(config.ShunyaConfigs)
	}
	s, err := InitStorage()
	if err != nil {
		t.Fatal(err)
	}
	// cleanups run in reverse order, so this runs before t.TempDir removes the files
	// TODO: replace with t.Cleanup(s.Close) once Storage.Close exists
	t.Cleanup(func() {
		if s.ctx.Err() != nil {
			return // the test closed it already
		}
		waitIdle(t, s)
		// the cleaner deletes by file number under the global DataDir; stop it before
		// the next test points DataDir somewhere else with the same file numbers
		s.compactionCleanTicker.Stop()
		s.cancel()
	})
	return s
}

// waitIdle blocks until every flushed memtable is written and no compaction is running.
func waitIdle(t *testing.T, s *Storage) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for len(*s.mtQPtr.Load()) > 1 || len(*s.compactionQPtr.Load()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("background work did not settle: flushed memtables waiting = %d, running compactions = %d",
				len(*s.mtQPtr.Load())-1, len(*s.compactionQPtr.Load()))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRandomOpsAgainstModel(t *testing.T) {
	s := newTestStorage(t)

	seed := uint64(rand.Int64())
	t.Logf("seed=%d", seed)
	r := rand.New(rand.NewPCG(seed, seed))

	validMap := map[string][]byte{}
	const numKeys = 2000
	const numOps = 50_000
	countPassW := 0
	countPassD := 0
	countPassR := 0
	countRR := 0

	check := func(k string) {
		got := get(t, s, []byte(k))
		want, ok := validMap[k]
		if !ok && got != nil {
			t.Logf("reads: %d, writes: %d, deletes: %d, reads that found a value: %d", countPassR, countPassW, countPassD, countRR)
			t.Fatalf("key %q: want not found, got %q (seed=%d)", k, got, seed)
		}
		if ok && !bytes.Equal(got, want) {
			t.Logf("reads: %d, writes: %d, deletes: %d", countPassR, countPassW, countPassD)
			t.Fatalf("key %q: want %q, got %q (seed=%d)", k, want, got, seed)
		}
		if len(got) != 0 {
			countRR++
		}
	}

	for i := 0; i < numOps; i++ {
		k := fmt.Sprintf("key-%05d", r.IntN(numKeys))
		switch p := r.IntN(100); {
		case p < 60:
			v := fmt.Appendf(nil, "val-%d-%s", i, bytes.Repeat([]byte("x"), r.IntN(200)))
			put(s, []byte(k), v)
			validMap[k] = v
			countPassW++
		case p < 75:
			del(s, []byte(k))
			delete(validMap, k)
			countPassD++
		default:
			check(k)
			countPassR++
		}
	}
	for i := 0; i < numKeys; i++ {
		check(fmt.Sprintf("key-%05d", i))
	}
}

// The engine must not keep the caller's key and value slices: reusing one buffer
// for every Put, as a server reading requests does, must not change stored data.
func TestPutDoesNotKeepCallerBuffers(t *testing.T) {
	s := newTestStorage(t)

	buf := make([]byte, 0, 64)
	for i := range 100 {
		buf = fmt.Appendf(buf[:0], "key-%03d", i)
		key := buf[:len(buf)]
		buf = fmt.Appendf(buf, "val-%03d", i)
		value := buf[len(key):]
		if err := s.Put(key, value); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 100 {
		if got, want := get(t, s, fmt.Appendf(nil, "key-%03d", i)), fmt.Appendf(nil, "val-%03d", i); !bytes.Equal(got, want) {
			t.Fatalf("Get(key-%03d) = %q, want %q", i, got, want)
		}
	}
}
