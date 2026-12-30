package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/compaction"
)

// WAL replay starts after the LSN the manifest says is already in SSTs, so that
// LSN has to advance with every flush and survive a manifest replay.
func TestManifestRecordsFlushedLsn(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType

	a := flushL0(t, s, &lsn, kv{key: "k1", val: "a"}, kv{key: "k2", val: "a"})
	afterFirst := lsn
	if got := s.manifest.maxLsn; got != afterFirst {
		t.Fatalf("after first flush: manifest max LSN = %d, want %d", got, afterFirst)
	}

	b := flushL0(t, s, &lsn, kv{key: "k3", val: "b"})
	if got := s.manifest.maxLsn; got != lsn {
		t.Fatalf("after second flush: manifest max LSN = %d, want %d", got, lsn)
	}

	// compaction output holds nothing newer, so it must not move the LSN backwards
	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a, b}, TargetFileSize: 1 << 30})
	if got := s.manifest.maxLsn; got != lsn {
		t.Fatalf("after compaction: manifest max LSN = %d, want %d", got, lsn)
	}

	replayed, err := InitManifest()
	if err != nil {
		t.Fatal(err)
	}
	if got := replayed.maxLsn; got != lsn {
		t.Fatalf("after manifest replay: max LSN = %d, want %d", got, lsn)
	}
}

func TestStartupRemovesOrphanSsts(t *testing.T) {
	s := newManualStorage(t)
	var lsn constants.LsnType

	a := flushL0(t, s, &lsn, kv{key: "k1", val: "a"})
	b := flushL0(t, s, &lsn, kv{key: "k2", val: "b"})
	// leave the compacted inputs on disk, as if the process died before the cleaner ran
	s.compactionCleanTicker.Stop()
	runCompaction(t, s, &compaction.Plan{InputLevel: 0, OutputLevel: 1, InputFileNums: []uint64{a, b}, TargetFileSize: 1 << 30})
	live := liveFiles(s)

	dataDir := config.ShunyaConfigs.DataDir
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dataDir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// an SST a crashed flush or compaction wrote but never recorded
	orphan := s.manifest.maxSStFileNum + 10
	write(fmt.Sprintf("%016d.sst", orphan))
	// files that are not SSTs must be left alone
	write("CURRENT")
	write("notes.txt")

	if _, err := InitManifest(); err != nil {
		t.Fatal(err)
	}

	if got := diskFiles(t); !slices.Equal(got, live) {
		t.Fatalf("SSTs on disk after startup = %v, want exactly the live files %v (compacted inputs %d, %d and orphan %d removed)",
			got, live, a, b, orphan)
	}
	for _, name := range []string{"CURRENT", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(dataDir, name)); err != nil {
			t.Fatalf("startup cleanup removed %s, which is not an SST: %v", name, err)
		}
	}
}
