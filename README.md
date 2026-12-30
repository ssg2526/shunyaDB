# ShunyaDB

[![CI](https://github.com/ssg2526/shunyaDB/actions/workflows/ci.yml/badge.svg)](https://github.com/ssg2526/shunyaDB/actions/workflows/ci.yml)

<p align="center">
  <img src="docs/logo.png" alt="ShunyaDB" width="256">
</p>

ShunyaDB is a persistent key-value store written in Go, built from scratch on a
log-structured merge tree (LSM tree): writes go to a write-ahead log and an in-memory
memtable, and are flushed to sorted files on disk that are merged by leveled
compaction. Data survives restarts and crashes.

The LSM design itself is well established and widely used. ShunyaDB doesn't build on
an existing engine, because the point was to understand a database down to its lowest
level: every layer, from the WAL format and the memtable to SST
files, compaction, concurrency and crash recovery, is implemented here rather than
borrowed. Owning every layer also makes it a good place to try out new ideas, and the
project may take a more specific direction if any of the idea proves worth following.

**Status:** young and experimental. The engine is complete and crash-safe, and its
tests cover concurrency, crash recovery and shutdown under the race detector. It
hasn't yet been run under long-running or production workloads, and since it is a
place for experiments, the API, wire protocol and on-disk format may still change
between versions. Evaluate it accordingly before trusting it with important data.

## What's there

- **Write path:** writes are appended to a write-ahead log and applied to a skiplist
  memtable. Concurrent writes are grouped into batches, so one WAL write (and one
  fsync, if enabled) covers many of them.
- **Storage:** full memtables are flushed to sorted, immutable SST files with a block
  index. Leveled compaction merges them on a single background thread.
- **Reads:** point lookups and range scans with pagination. Each request reads a
  consistent view at the moment it starts. Recently used blocks and indexes are cached.
- **Recovery:** on restart, the manifest rebuilds the set of live files and the WAL is
  replayed from the last flushed point. A record cut off by a crash is discarded, and
  files a crash left behind are cleaned up. WAL records and SST blocks carry checksums
  that are verified when they are read.
- **Server and client:** a TCP server with a small length-prefixed protocol, a Go
  client library, and an interactive command-line client.

## Current scope

Worth knowing before trying it out:

- Single node only: no replication or clustering.
- Keys and values can't contain whitespace: the protocol separates arguments with spaces.
- No authentication or TLS.
- Compaction runs on a single background thread, and writes are not slowed down when it
  falls behind.
- With `wal_should_fsync: false` (the default), a crash can lose roughly the last
  `wal_flush_interval_millis` of acknowledged writes. For durable writes, set
  `wal_should_fsync: true`: each batch of writes is then fsynced to the WAL before it
  is acknowledged.
- No compression.
- Range pages are independent requests: a scan over several pages is not a single snapshot.

## Getting started

Requires Go 1.25 or newer.

```sh
git clone https://github.com/ssg2526/shunyaDB.git
cd shunyaDB/cmd
go run ./shunyad          # starts the server on localhost:4345
```

The server reads `config.yaml` from the parent directory (or from `/etc/shunyaDB/`),
and the default data directories are relative to where it runs, so the commands here
are run from `cmd/`. Data then goes to `cmd/data/`.

In another terminal, open the interactive client:

```sh
cd shunyaDB/cmd
go run ./shunyactl        # or: go run ./shunyactl -addr host:port
```

```text
> set user:1 alice
OK
> get user:1
alice
> set user:2 bob
OK
> range user: 10
user:1 alice
user:2 bob
(end)
> del user:1
OK
> get user:1
(nil)
```

Commands:

| Command | Result |
|---|---|
| `get <key>` | the value, or `(nil)` if the key doesn't exist |
| `set <key> <value>` | `OK` |
| `del <key>` | `OK` |
| `range <start> [end] <limit>` | up to `limit` entries from `start` onwards, stopping before `end` |

## Go client

```go
import "github.com/ssg2526/shunyaDB/client"

c, err := client.Dial("localhost:4345")
if err != nil {
	log.Fatal(err)
}
defer c.Close()

if err := c.Set([]byte("user:1"), []byte("alice")); err != nil {
	log.Fatal(err)
}

value, err := c.Get([]byte("user:1")) // nil if the key doesn't exist
if err != nil {
	log.Fatal(err)
}
fmt.Printf("user:1 = %s\n", value)

// page through a range; next is nil once there is nothing left
for start := []byte("user:"); start != nil; {
	entries, next, err := c.Range(start, nil, 100)
	if err != nil {
		log.Fatal(err)
	}
	for _, e := range entries {
		fmt.Printf("%s = %s\n", e.Key, e.Value)
	}
	start = next
}
```

A `Client` holds one connection and is safe for concurrent use; concurrent calls take
turns on that connection.

## Protocol

Every request and reply is a frame: a 4-byte little-endian length followed by that
many bytes. A request is the command and its arguments separated by single spaces,
for example `set user:1 alice`.

| Reply | Meaning |
|---|---|
| `OK` | the write was applied |
| `(nil)` | `get` found no value |
| the value | `get` found a value |
| `key value` lines, then `NEXT <key>` or `END` | a `range` page; `NEXT` gives the start key of the following page |
| `ERR <message>` | the command failed in the engine |
| `command failed` | the request could not be parsed |

Frames larger than 64 MB are rejected and the connection is closed.

## Configuration

All settings live in [`config.yaml`](config.yaml).

| Setting | Default | Meaning |
|---|---|---|
| `host`, `port` | `localhost`, `4345` | address the server listens on |
| `data_dir` | `./data/` | SST files |
| `wal_dir` | `./data/wal/` | write-ahead log segments |
| `manifest_dir` | `./data/manifest/` | manifest files |
| `wal_should_fsync` | `false` | fsync the WAL before acknowledging each batch of writes |
| `wal_flush_interval_millis` | `1000` | how often the WAL buffer is written out when fsync is off |
| `wal_max_segment_size` | 64 MB | size at which a new WAL segment is started |
| `wal_rm_old_segment_interval_ms` | `30000` | how often fully flushed WAL segments are deleted |
| `memtable_flush_size_bytes` | 64 MB | memtable size at which it is flushed to an SST |
| `max_flush_queue_size` | `4` | memtables that may wait for a flush before writes slow down |
| `idle_flush_interval_ms` | `1800000` | a memtable older than this is flushed even if it isn't full |
| `sst_flush_threshold_bytes` | 64 MB | target size of SST files written by compaction |
| `l0_file_threshold` | `4` | number of L0 files that triggers a compaction into L1 |
| `ln_size_threshold_multiplier` | `10` | each level may hold this many times more data than the previous one |
| `max_sst_levels` | `10` | number of levels |
| `max_write_batch_processing_count` | `1024` | most writes grouped into one batch |
| `max_write_batch_processing_bytes` | 1 MB | most bytes grouped into one batch |
| `block_cache_size_byte` | 1 GB | cache for SST data blocks |
| `sst_index_cache_size` | 64 MB | cache for SST block indexes |
| `open_sst_cache_size` | `5000` | SST files kept open |

With the defaults, up to five memtables (one active, four waiting to be flushed) can
be in memory at once, about 320 MB, plus the two caches.

## How it works

**Writes.** `Put` and `Del` hand their request to a single write coordinator. It takes
every request that is already waiting, assigns them consecutive log sequence numbers
(LSNs), writes them to the WAL in one batch, applies them to the memtable in LSN
order, and then makes them visible to readers. When the memtable is full it is frozen,
a new one takes its place, and a background flush writes the frozen one to an L0 SST
file and records it in the manifest.

**Reads.** A read takes the latest visible LSN and looks through the memtables, newest
first, then the SST files level by level. Files a reader is using are kept on disk
until it is done, even if compaction has replaced them in the meantime.

**Compaction.** When L0 has too many files, or a deeper level grows past its size
limit, the overlapping files are merged into the next level, keeping only the newest
version of each key. Delete markers are dropped once no deeper level could still hold
an older value. Compactions run one after another on a single background thread.

**Recovery.** The manifest is replayed to rebuild the list of live SST files and the
highest flushed LSN. The WAL is then replayed from that point into the memtable. WAL
segments whose records are all flushed are deleted in the background, always keeping
the newest.

## Benchmarks

Write benchmarks on an 8-vCPU machine with a local NVMe disk, fsync off, 100-byte
values, in-process: about 283k sequential and 147k random writes per second sustained
with 2.4 GB of data, and about 91k random writes per second sustained with 60 GB, where
compaction on a single thread becomes the limit. Reads haven't been measured yet.

Setup, all numbers, raw output and how to reproduce them are in
[`benchmarks/`](benchmarks/README.md).

## Development

Run the same checks as CI (formatting, vet, build and all tests with the race
detector):

```sh
./scripts/check.sh
```

To run them automatically before every push:

```sh
printf '#!/bin/sh\nexec ./scripts/check.sh\n' > .git/hooks/pre-push
chmod +x .git/hooks/pre-push
```

To check that a change hasn't made writes much slower, compare your working tree with
a commit (default `HEAD`) in a short benchmark run, about 5 minutes:

```sh
./scripts/bench-quick.sh          # or: ./scripts/bench-quick.sh main
```

It fails if a median is more than 10% slower (`BENCH_THRESHOLD`). The other settings
are listed at the top of the script.

### Layout

| Path | Contents |
|---|---|
| `cmd/shunyad` | the server |
| `cmd/shunyactl` | the interactive client |
| `client` | the Go client library |
| `internal/server` | connection handling and the wire protocol |
| `internal/storage` | the engine: write coordinator, flushes, compaction, manifest, reads |
| `internal/wal` | write-ahead log |
| `internal/memtable`, `internal/ds/skiplist` | memtable |
| `internal/sstable` | SST format, iterators and caches |
| `internal/compaction` | choosing what to compact |
| `internal/iterator` | merge and visibility iterators |
| `config` | configuration loading |

## License

ShunyaDB is licensed under the [Apache License, Version 2.0](LICENSE).
