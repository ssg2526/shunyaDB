package storage

import (
	"bytes"
	"testing"

	"github.com/ssg2526/shunyaDB/internal/constants"
	"github.com/ssg2526/shunyaDB/internal/sstable"
)

// A range can start on the last key of an SST while every version of that key is
// newer than the range's snapshot. The file then has nothing to return.
func TestRangeSeekPastLastBlock(t *testing.T) {
	big := string(bytes.Repeat([]byte("x"), sstable.SSTABLE_BLOCK_SIZE_BYTES))

	cases := []struct {
		name  string
		first string // value of "a"; a block-sized one puts "z" in a second block
	}{
		{name: "single block", first: "v"},
		{name: "several blocks", first: big},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newManualStorage(t)
			var lsn constants.LsnType
			flushL0(t, s, &lsn, kv{key: "a", val: tc.first}, kv{key: "z", val: "new"})

			// a snapshot taken after "a" was written and before "z" was
			s.visibleLsn.Store(uint64(lsn - 1))

			resp := s.Range([]byte("z"), nil, 10)
			if resp.Err != nil {
				t.Fatalf("Range: %v", resp.Err)
			}
			if len(resp.Data) != 0 || resp.ContinuationToken != nil {
				t.Fatalf("Range returned %d entries (token %v), want none", len(resp.Data), resp.ContinuationToken)
			}
		})
	}
}
