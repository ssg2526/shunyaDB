package storage

import (
	"encoding/binary"

	constants "github.com/ssg2526/shunyaDB/internal/common"
)

const (
	walCmdOpSize     = 1
	walCmdKeyLenSize = 4
	walCmdValLenSize = 4
)

func EncodeWalCommandBatch(writeRequests []*writeReq) [][]byte {
	encoded := make([][]byte, len(writeRequests))

	for i := 0; i < len(writeRequests); i++ {
		commandSize := walCmdOpSize + walCmdKeyLenSize + len(writeRequests[i].key) + walCmdValLenSize + len(writeRequests[i].value)
		encoded[i] = make([]byte, commandSize)
	}

	for i, writeReq := range writeRequests {
		if writeReq == nil {
			return encoded
		}
		offset := 0

		encoded[i][offset] = byte(writeReq.op)
		offset += walCmdOpSize

		binary.LittleEndian.PutUint32(encoded[i][offset:], uint32(len(writeReq.key)))
		offset += walCmdKeyLenSize
		copy(encoded[i][offset:], writeReq.key)
		offset += len(writeReq.key)

		binary.LittleEndian.PutUint32(encoded[i][offset:], uint32(len(writeReq.value)))
		offset += walCmdValLenSize
		copy(encoded[i][offset:], writeReq.value)
	}

	return encoded
}

func DecodeWalCommand(data []byte) (op constants.EntryType, key []byte, value []byte) {
	offset := 0
	op = constants.EntryType(data[offset])
	offset += walCmdOpSize

	keyLen := binary.LittleEndian.Uint32(data[offset:])
	offset += walCmdKeyLenSize
	key = data[offset : offset+int(keyLen)]
	offset += int(keyLen)

	valLen := binary.LittleEndian.Uint32(data[offset:])
	offset += walCmdValLenSize
	value = data[offset : offset+int(valLen)]

	return op, key, value
}
