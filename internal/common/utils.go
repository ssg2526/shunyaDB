package common

import (
	"bytes"
	"cmp"
)

func CompareInternalKey(a, b InternalKey) int {
	if c := bytes.Compare(a.Key, b.Key); c != 0 {
		return c
	}
	return cmp.Compare(b.Lsn, a.Lsn)
}

func UvarintLen(x uint64) int {
	n := 1
	for x >= 0x80 {
		x >>= 7
		n++
	}
	return n
}
