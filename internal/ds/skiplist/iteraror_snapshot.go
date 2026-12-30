package skiplist

import (
	"bytes"

	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/iterator"
)

type SkipListIterator struct {
	head    *Node // to be checked if this is needed later
	node    *Node
	version *Version
	err     error
}

func (skiplist *Skiplist) NewSkipListIterator() iterator.Iterator {
	return &SkipListIterator{
		head:    skiplist.head,
		node:    skiplist.head,
		version: nil,
		err:     nil,
	}
}

func (it *SkipListIterator) Valid() bool {
	if it == nil || it.node == nil {
		return false
	}
	return true
}

func (it *SkipListIterator) SeekGE(key []byte, lsn constants.LsnType) {
	currNode := it.head

	for i := len(currNode.next) - 1; i >= 0; i-- {
		nextNode := currNode.next[i].Load()
		for nextNode != nil && bytes.Compare(nextNode.key, key) < 0 {
			currNode = nextNode
			nextNode = nextNode.next[i].Load()
		}
	}

	it.node = currNode.next[0].Load()
	if it.node == nil {
		return
	}

	it.version = it.node.version.Load()
	if bytes.Equal(it.node.key, key) {
		for it.version != nil {
			if it.version.lsn <= lsn {
				return
			}
			it.version = it.version.next
		}
	}
	it.version = it.node.version.Load()
}

func (it *SkipListIterator) Next() {
	if it.Valid() {
		if it.version.next != nil {
			it.version = it.version.next
			return
		}

		it.node = it.node.next[0].Load()
		if it.node != nil {
			it.version = it.node.version.Load()
		}
	}
}

func (it *SkipListIterator) First() {
	it.node = it.head.next[0].Load()
	if it.node != nil {
		it.version = it.node.version.Load()
	}
}

func (it *SkipListIterator) Key() constants.InternalKey {
	if it.Valid() {
		return constants.InternalKey{
			Key:       it.node.key,
			Lsn:       it.version.lsn,
			EntryType: it.version.entryType,
		}
	}
	return constants.InternalKey{}
}

func (it *SkipListIterator) Value() []byte {
	if !it.Valid() {
		return nil
	}

	return it.version.value
}

func (it *SkipListIterator) Error() error {
	return it.err
}

func (it *SkipListIterator) Close() {
	it.node = nil
	it.head = nil
	it.version = nil
}
