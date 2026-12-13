package skiplist

import (
	"bytes"
	"math/rand"
	"sync/atomic"

	constants "github.com/ssg2526/shunya/internal/constants"
)

type Node struct {
	key     []byte
	version atomic.Pointer[Version]
	next    []atomic.Pointer[Node]
}

type Version struct {
	value     []byte
	lsn       constants.LsnType
	entryType constants.EntryType
	next      *Version
}

type Skiplist struct {
	threshold float64
	maxLevel  int
	head      *Node
	size      int
}

func newNode(key []byte, value []byte, lsn constants.LsnType, entryType constants.EntryType, lvl int) *Node {
	node := &Node{key: key, next: make([]atomic.Pointer[Node], lvl+1)}
	version := Version{value: value, lsn: lsn, entryType: entryType, next: nil}
	node.version.Store(&version)
	return node
}

func NewSkiplist(threshold float64, maxLevel int) *Skiplist {
	return &Skiplist{
		head: &Node{
			key:  nil,
			next: make([]atomic.Pointer[Node], maxLevel),
		},
		threshold: threshold,
		maxLevel:  maxLevel}
}

func shouldMoveToNextLvl(threshold float64) bool {
	rand_toss := rand.Float64()
	return rand_toss > threshold
}

func (skipList *Skiplist) Get(key []byte, snapshotLsn constants.LsnType) ([]byte, constants.LookupResult) {
	curr := skipList.head

	for i := skipList.maxLevel - 1; i >= 0; i-- {
		next := curr.next[i].Load()
		for next != nil && bytes.Compare(next.key, key) < 0 {
			curr = next
			next = next.next[i].Load()
		}
		if next != nil && bytes.Equal(next.key, key) {
			curVersion := next.version.Load()

			for curVersion != nil {
				if curVersion.lsn <= snapshotLsn {
					if curVersion.entryType == constants.DelEntry {
						return nil, constants.KeyDeleted
					}
					return curVersion.value, constants.KeyFound
				}
				curVersion = curVersion.next
			}
			return nil, constants.KeyNotFound
		}
	}
	return nil, constants.KeyNotFound
}

func (skipList *Skiplist) Put(key []byte, value []byte, lsn constants.LsnType, entryType constants.EntryType) {
	nodeList := make([]*Node, skipList.maxLevel)

	curr := skipList.head

	for i := skipList.maxLevel - 1; i >= 0; i-- {
		next := curr.next[i].Load()
		for next != nil && bytes.Compare(next.key, key) < 0 {
			curr = next
			next = next.next[i].Load()
		}
		nodeList[i] = curr
	}

	target := nodeList[0].next[0].Load()
	if target != nil && bytes.Equal(target.key, key) {
		targetVersion := target.version.Load()
		if targetVersion.lsn < lsn {
			newVersion := &Version{value: value, lsn: lsn, entryType: entryType, next: targetVersion}
			target.version.Store(newVersion)
			skipList.size += len(value) + 8
			return
		}
		panic("larger lsn found") // to be handled later
	}

	insertLvl := 0

	for shouldMoveToNextLvl(skipList.threshold) {
		insertLvl++
		if insertLvl >= skipList.maxLevel {
			insertLvl = skipList.maxLevel - 1
			break
		}
	}

	node := newNode(key, value, lsn, entryType, insertLvl)

	for i := 0; i < len(nodeList) && i <= insertLvl; i++ {
		nodeNext := nodeList[i].next[i].Load()
		node.next[i].Store(nodeNext)
		nodeList[i].next[i].Store(node)
	}
	skipList.size += len(key) + len(value) + 8 // to be improved lated
}

func (skiplist *Skiplist) Size() int {
	return skiplist.size
}

func (skiplist *Skiplist) Validate() bool {
	return true
}
