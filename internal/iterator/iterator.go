// iterator for scanning the keys in paginated way
package iterator

import constants "github.com/ssg2526/shunyaDB/internal/common"

type Iterator interface {
	SeekGE(key []byte, lsn constants.LsnType)
	Next()
	First()
	Valid() bool
	Key() constants.InternalKey
	Value() []byte
	Error() error
	Close()
}
