package compaction

type Plan struct {
	InputLevel     int
	OutputLevel    int
	FileNums       []uint64
	DropTombstones bool
	TargetFileSize uint64
}
