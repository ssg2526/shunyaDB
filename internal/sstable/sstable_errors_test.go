package sstable

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/constants"
	"github.com/ssg2526/shunyaDB/internal/ds/skiplist"
	"github.com/ssg2526/shunyaDB/internal/iterator"
)

var errDisk = errors.New("no space left on device")

type failingFile struct {
	writeErr, syncErr error
}

func (f failingFile) Write(p []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return len(p), nil
}
func (f failingFile) Sync() error  { return f.syncErr }
func (f failingFile) Close() error { return nil }

func testConfig(t *testing.T, writeBufferSize int) {
	t.Helper()
	prev := config.ShunyaConfigs
	t.Cleanup(func() { config.ShunyaConfigs = prev })
	config.ShunyaConfigs = &config.ShunyaDBConfig{DataDir: t.TempDir(), SSTWriteBufferSize: writeBufferSize}
}

func entries(valueSize int) iterator.Iterator {
	list := skiplist.NewSkiplist(0.5, 4)
	list.Put([]byte("k"), bytes.Repeat([]byte("v"), valueSize), 1, constants.PutEntry)
	it := list.NewSkipListIterator()
	it.First()
	return it
}

// Every failed write or sync has to reach the caller.
func TestFlushReportsIOErrors(t *testing.T) {
	cases := []struct {
		name      string
		valueSize int
		buffer    int
		file      failingFile
		inStream  bool // fails in FlushStream rather than FinishFlush
	}{
		{name: "data block write", valueSize: 2 * SSTABLE_BLOCK_SIZE_BYTES, buffer: 16, file: failingFile{writeErr: errDisk}, inStream: true},
		{name: "last block write", valueSize: 100, buffer: 16, file: failingFile{writeErr: errDisk}},
		{name: "final buffer flush", valueSize: 100, buffer: 1 << 20, file: failingFile{writeErr: errDisk}},
		{name: "sync", valueSize: 100, buffer: 16, file: failingFile{syncErr: errDisk}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testConfig(t, tc.buffer)
			sst, err := OpenSSTable(1)
			if err != nil {
				t.Fatal(err)
			}
			sst.sstFile.Close()
			sst.sstFile = tc.file
			sst.bufWriter.Reset(tc.file)

			streamErr := sst.FlushStream(entries(tc.valueSize))
			if tc.inStream {
				if !errors.Is(streamErr, errDisk) {
					t.Fatalf("FlushStream = %v, want %v", streamErr, errDisk)
				}
				return
			}
			if streamErr != nil {
				t.Fatalf("FlushStream: %v", streamErr)
			}
			if err := sst.FinishFlush(); !errors.Is(err, errDisk) {
				t.Fatalf("FinishFlush = %v, want %v", err, errDisk)
			}
		})
	}
}

func TestOpenSSTableDoesNotTouchExistingFiles(t *testing.T) {
	testConfig(t, 16)
	if err := os.WriteFile(sstPath(1), []byte("leftover"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSSTable(1); !errors.Is(err, os.ErrExist) {
		t.Fatalf("OpenSSTable over an existing file = %v, want %v", err, os.ErrExist)
	}
	if got, err := os.ReadFile(sstPath(1)); err != nil || string(got) != "leftover" {
		t.Fatalf("existing file is now %q, %v", got, err)
	}
}

func TestAbortRemovesTheFile(t *testing.T) {
	testConfig(t, 16)
	sst, err := OpenSSTable(1)
	if err != nil {
		t.Fatal(err)
	}
	sst.Abort()
	if _, err := os.Stat(sstPath(1)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("aborted SST is still there: %v", err)
	}
}
