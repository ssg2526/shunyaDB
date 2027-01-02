package sstable

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"testing"

	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/iterator"
)

// sliceIterator feeds fixed entries to SSTable.FlushStream, which only uses Key and Value.
type sliceIterator struct {
	entries []SSTBlockEntry
	pos     int
}

func (it *sliceIterator) SeekGE(key []byte, lsn constants.LsnType) {}
func (it *sliceIterator) First()                                   { it.pos = 0 }
func (it *sliceIterator) Next()                                    { it.pos++ }
func (it *sliceIterator) Valid() bool                              { return it.pos < len(it.entries) }
func (it *sliceIterator) Key() constants.InternalKey               { return it.entries[it.pos].internalKey }
func (it *sliceIterator) Value() []byte                            { return it.entries[it.pos].value }
func (it *sliceIterator) Error() error                             { return nil }
func (it *sliceIterator) Close()                                   {}

func setTestConfig(t *testing.T) {
	t.Helper()
	config.ShunyaConfigs = &config.ShunyaDBConfig{
		DataDir:               t.TempDir(),
		SSTWriteBufferSize:    1 << 16,
		OpenSstLRUSize:        100,
		BlockCacheSizeByte:    1 << 20,
		SSTIndexCacheSizeByte: 1 << 20,
	}
}

// testEntries returns n entries in SST order: keys ascending, every fifth key also has an
// older version, and every seventh newest version is a delete. valueSize(i) gives the
// value length of entry i.
func testEntries(n int, valueSize func(i int) int) []SSTBlockEntry {
	entries := make([]SSTBlockEntry, 0, n)
	lsn := constants.LsnType(1_000_000)
	for i := 0; len(entries) < n; i++ {
		key := fmt.Appendf(nil, "key-%06d", i)
		versions := 1
		if i%5 == 0 {
			versions = 2
		}
		for v := 0; v < versions && len(entries) < n; v++ {
			entryType := constants.PutEntry
			value := bytes.Repeat([]byte{byte('a' + len(entries)%26)}, valueSize(len(entries)))
			if v == 0 && i%7 == 0 {
				entryType = constants.DelEntry
				value = nil
			}
			entries = append(entries, SSTBlockEntry{
				internalKey: constants.InternalKey{Key: key, Lsn: lsn, EntryType: entryType},
				value:       value,
			})
			lsn--
		}
	}
	return entries
}

func writeTestSST(t *testing.T, fileNum uint64, entries []SSTBlockEntry) {
	t.Helper()
	sst, err := OpenSSTable(fileNum)
	if err != nil {
		t.Fatal(err)
	}
	it := &sliceIterator{entries: entries}
	for it.Valid() {
		sst.FlushStream(it)
		it.Next()
	}
	sst.FinishFlush()
	sst.Close()
}

// iterate runs First and Next until the iterator ends and returns what it saw. A panic,
// or more than limit entries (a Next that never ends), fails the test instead of
// stopping or hanging the whole run.
func iterate(t *testing.T, it iterator.Iterator, limit int) (got []SSTBlockEntry) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("iterator panicked after %d entries: %v", len(got), r)
		}
	}()
	for it.First(); it.Valid(); it.Next() {
		got = append(got, SSTBlockEntry{internalKey: it.Key(), value: it.Value()})
		if len(got) > limit {
			t.Fatalf("iterator returned more than %d entries; is Next ending?", limit)
		}
	}
	return got
}

// readAll reads the whole file with the compaction iterator and fails the test on an error.
func readAll(t *testing.T, ctx context.Context, fileNum uint64, limit int) []SSTBlockEntry {
	t.Helper()
	it := NewCompactionIterator(ctx, fileNum)
	defer it.Close()

	got := iterate(t, it, limit)
	if err := it.Error(); err != nil {
		t.Fatalf("compaction iterator: %v (after %d entries)", err, len(got))
	}
	return got
}

func checkEntries(t *testing.T, got, want []SSTBlockEntry) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("read %d entries, wrote %d", len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if !bytes.Equal(g.internalKey.Key, w.internalKey.Key) || g.internalKey.Lsn != w.internalKey.Lsn ||
			g.internalKey.EntryType != w.internalKey.EntryType || !bytes.Equal(g.value, w.value) {
			t.Fatalf("entry %d = %q@%d type %d (%d-byte value), want %q@%d type %d (%d-byte value)", i,
				g.internalKey.Key, g.internalKey.Lsn, g.internalKey.EntryType, len(g.value),
				w.internalKey.Key, w.internalKey.Lsn, w.internalKey.EntryType, len(w.value))
		}
	}
}

func TestCompactionIteratorReadsAllEntries(t *testing.T) {
	tests := []struct {
		name      string
		n         int
		valueSize func(i int) int
	}{
		{"one entry", 1, func(int) int { return 10 }},
		{"one block", 20, func(int) int { return 50 }},
		// about 1 MB and about 250 blocks: many batches, the last one partly filled
		{"many batches", 8000, func(i int) int { return 100 + i%50 }},
		// values bigger than a block, so each block holds one entry
		{"entries bigger than a block", 200, func(i int) int { return 5000 + i }},
		// 1 MB blocks, bigger than any batch size: a batch must still take a block whole
		{"block bigger than a batch", 3, func(int) int { return 1 << 20 }},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setTestConfig(t)
			fileNum := uint64(i + 1)
			want := testEntries(tc.n, tc.valueSize)
			writeTestSST(t, fileNum, want)

			checkEntries(t, readAll(t, context.Background(), fileNum, len(want)), want)
		})
	}
}

// The compaction iterator must return exactly what the cached iterator that Range uses
// returns.
func TestCompactionIteratorMatchesCachedIterator(t *testing.T) {
	setTestConfig(t)
	entries := testEntries(8000, func(i int) int { return i % 300 })
	writeTestSST(t, 1, entries)

	cached := NewIterator(context.Background(), 1, InitCacheManager(), constants.Range)
	defer cached.Close()
	want := iterate(t, cached, len(entries))
	if err := cached.Error(); err != nil {
		t.Fatal(err)
	}

	checkEntries(t, readAll(t, context.Background(), 1, len(entries)), want)
}

// Keys and values from earlier batches must stay unchanged while later batches are read:
// compaction keeps the previous key, and the entries of the output block it hasn't
// written yet. readAll holds every entry until the end, so a reused read buffer shows
// up here as wrong keys or values.
func TestCompactionIteratorKeepsEarlierBatches(t *testing.T) {
	setTestConfig(t)
	want := testEntries(8000, func(int) int { return 100 })
	writeTestSST(t, 1, want)

	checkEntries(t, readAll(t, context.Background(), 1, len(want)), want)
}

// A damaged block must end the iteration with an error, never look like the end of the
// file: compaction would then write an output that is missing the rest of the data.
func TestCompactionIteratorReportsCorruptBlock(t *testing.T) {
	setTestConfig(t)
	entries := testEntries(8000, func(int) int { return 100 })
	writeTestSST(t, 1, entries)

	// damage a byte in the last data block, so the first batches read fine
	it := NewCompactionIterator(context.Background(), 1).(*SSTCompactionIterator)
	if err := it.loadIndex(); err != nil {
		t.Fatal(err)
	}
	lastBlock := it.sstIndex.IndexEntries[len(it.sstIndex.IndexEntries)-1]
	it.Close()

	filePath := path.Join(config.ShunyaConfigs.DataDir, fmt.Sprintf("%016d", 1)+".sst")
	f, err := os.OpenFile(filePath, os.O_RDWR, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0xff}, int64(lastBlock.BlockOffset)+3); err != nil {
		t.Fatal(err)
	}
	f.Close()

	it2 := NewCompactionIterator(context.Background(), 1)
	defer it2.Close()
	got := iterate(t, it2, len(entries))
	if it2.Error() == nil {
		t.Fatalf("read %d of %d entries from a damaged file with no error", len(got), len(entries))
	}
}

func TestCompactionIteratorSeekGEIsAnError(t *testing.T) {
	setTestConfig(t)
	writeTestSST(t, 1, testEntries(10, func(int) int { return 10 }))

	it := NewCompactionIterator(context.Background(), 1)
	defer it.Close()
	it.SeekGE([]byte("key-000001"), 1)
	if it.Valid() || it.Error() == nil {
		t.Fatalf("SeekGE: valid %v, error %v; want not valid and an error", it.Valid(), it.Error())
	}
}

// The writer must copy MinKey and MaxKey: they live in the version for as long as the file
// exists, and must not keep the input's buffers (a compaction read batch) in memory.
func TestFinishFlushCopiesMinAndMaxKey(t *testing.T) {
	setTestConfig(t)
	entries := testEntries(10, func(int) int { return 10 })
	sst, err := OpenSSTable(1)
	if err != nil {
		t.Fatal(err)
	}
	it := &sliceIterator{entries: entries}
	for it.Valid() {
		sst.FlushStream(it)
		it.Next()
	}
	sst.FinishFlush()
	sst.Close()

	first, last := entries[0].internalKey.Key, entries[len(entries)-1].internalKey.Key
	if !bytes.Equal(sst.MinKey, first) || !bytes.Equal(sst.MaxKey, last) {
		t.Fatalf("MinKey %q, MaxKey %q; want %q, %q", sst.MinKey, sst.MaxKey, first, last)
	}
	if &sst.MinKey[0] == &first[0] || &sst.MaxKey[0] == &last[0] {
		t.Fatal("MinKey or MaxKey shares memory with the input keys; copy them in FinishFlush")
	}
}
