package compaction

import (
	"bufio"
	"bytes"

	"github.com/ssg2526/shunya/internal/constants"
	"github.com/ssg2526/shunya/internal/iterator"
)

type Compaction struct {
	bufWriter *bufio.Writer
}

func (compaction *Compaction) compact(sstIterators []iterator.Iterator) {
	mIt := iterator.NewMergeIterator(sstIterators)
	mIt.First()

	prev := constants.InternalKey{Key: nil}

	for mIt.Valid() {
		if prev.Key != nil && bytes.Equal(mIt.Key().Key, prev.Key) {
			mIt.Next()
			continue
		}
		prev = mIt.Key()

		mIt.Next()
	}
}
