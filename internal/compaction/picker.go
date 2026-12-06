package compaction

import (
	"github.com/ssg2526/shunya/config"
	"github.com/ssg2526/shunya/internal/sstable"
)

type Plan struct {
	InputLevel     int
	OutputLevel    int
	FileNums       []uint64
	DropTombstones bool
	TargetFileSize uint64
}

type LevelPicker struct {
	L0FileThreshold    int
	LnSizeThresholdMul int
}

func NewLevelPicker() *LevelPicker {
	return &LevelPicker{
		L0FileThreshold:    config.ShunyaConfigs.L0FileThreshold,
		LnSizeThresholdMul: config.ShunyaConfigs.LnSizeThresholdMultiplier,
	}
}

func (lvlPicker *LevelPicker) Pick(level [][]sstable.SSTableMeta) *Plan {
	return nil
}
