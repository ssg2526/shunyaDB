package constants

type EntryType uint8

const (
	PutEntry EntryType = iota
	DelEntry
)

type LookupResult uint8

const (
	KeyNotFound LookupResult = iota
	KeyFound
	KeyDeleted
)

type IteratorMode uint8

const (
	Point IteratorMode = iota
	Range
)

type CompactionStrategy uint8

const (
	Level CompactionStrategy = iota
)

type LsnType uint64
