package compaction

import (
	"bytes"

	"github.com/ssg2526/shunya/config"
	"github.com/ssg2526/shunya/internal/sstable"
)

type Plan struct {
	InputLevel     int
	OutputLevel    int
	InputFileNums  []uint64
	OutputFileNums []uint64
	DropTombstones bool
	TargetFileSize uint64
}

type LevelPicker struct {
	L0FileThreshold    int
	LnSizeThresholdMul int
	L0Size             int
}

func NewLevelPicker() *LevelPicker {
	return &LevelPicker{
		L0FileThreshold:    config.ShunyaConfigs.L0FileThreshold,
		LnSizeThresholdMul: config.ShunyaConfigs.LnSizeThresholdMultiplier,
		L0Size:             config.ShunyaConfigs.L0FileThreshold * config.ShunyaConfigs.SSTableFlushThresholdByte,
	}
}

func (lvlPicker *LevelPicker) Pick(levels [][]sstable.SSTableMeta) *Plan {
	for lvlIndex, level := range levels {
		if len(level) == 0 {
			continue
		}
		if lvlIndex == 0 {
			if len(level) >= lvlPicker.L0FileThreshold {

				inputOverLapFiles, outputOverlapFiles := lvlPicker.findOverlappingFilesForInputAndTargetLevels(levels, lvlIndex, lvlIndex+1)
				return &Plan{
					InputLevel:     lvlIndex,
					OutputLevel:    lvlIndex + 1,
					DropTombstones: levelsBelowEmpty(levels, lvlIndex+1),
					TargetFileSize: uint64(config.ShunyaConfigs.SSTableFlushThresholdByte),
					InputFileNums:  inputOverLapFiles,
					OutputFileNums: outputOverlapFiles,
				}
			}
		} else {
			if lvlIndex >= config.ShunyaConfigs.MaxSSTLevel-1 {
				return nil
			}
			lvlSize := 0
			for _, sstMeta := range level {
				lvlSize += int(sstMeta.SstSize)
			}
			lvlThreshold := lvlPicker.levelThreshold(lvlIndex)

			if lvlSize >= lvlThreshold {
				outputLevel := lvlIndex + 1
				dropTombstone := levelsBelowEmpty(levels, outputLevel)
				inputOverLapFiles, outputOverlapFiles := lvlPicker.findOverlappingFilesForInputAndTargetLevels(levels, lvlIndex, lvlIndex+1)
				return &Plan{
					InputLevel:     lvlIndex,
					OutputLevel:    outputLevel,
					DropTombstones: dropTombstone,
					TargetFileSize: uint64(config.ShunyaConfigs.SSTableFlushThresholdByte),
					InputFileNums:  inputOverLapFiles,
					OutputFileNums: outputOverlapFiles,
				}
			}
		}
	}
	return nil
}

func levelsBelowEmpty(levels [][]sstable.SSTableMeta, outputLevel int) bool {
	for _, level := range levels[outputLevel+1:] {
		if len(level) > 0 {
			return false
		}
	}
	return true
}

func (lvlPicker *LevelPicker) levelThreshold(level int) int {
	lvlThreshold := lvlPicker.L0Size
	for range level - 1 {
		lvlThreshold *= lvlPicker.LnSizeThresholdMul
	}
	return lvlThreshold
}

func (lvlPicker *LevelPicker) findOverlappingFilesForInputAndTargetLevels(levels [][]sstable.SSTableMeta, inputLevel int, outputLevel int) ([]uint64, []uint64) {
	inputResult := make([]uint64, 0)
	outputResult := make([]uint64, 0)

	inputlvl := levels[inputLevel]
	outputLvl := levels[outputLevel]
	inputResult = append(inputResult, inputlvl[0].SstFileNum)

	if inputLevel == 0 {
		sstMeta := inputlvl[0]
		minKey := sstMeta.MinKey
		maxKey := sstMeta.MaxKey
		found := make([]bool, len(inputlvl))
		for i := 0; i < len(inputlvl); i++ {
			for j := i + 1; j < len(inputlvl); j++ {
				if bytes.Compare(inputlvl[i].MinKey, inputlvl[j].MaxKey) <= 0 && bytes.Compare(inputlvl[i].MaxKey, inputlvl[j].MinKey) >= 0 {
					found[i] = true
					found[j] = true
					if bytes.Compare(inputlvl[i].MinKey, minKey) < 0 {
						minKey = inputlvl[i].MinKey
					}
					if bytes.Compare(inputlvl[j].MinKey, minKey) < 0 {
						minKey = inputlvl[j].MinKey
					}
					if bytes.Compare(inputlvl[i].MaxKey, maxKey) > 0 {
						maxKey = inputlvl[i].MaxKey
					}
					if bytes.Compare(inputlvl[j].MaxKey, maxKey) > 0 {
						maxKey = inputlvl[j].MaxKey
					}
				}
			}
		}

		for i, fnd := range found {
			if fnd && i != 0 {
				inputResult = append(inputResult, inputlvl[i].SstFileNum)
			}
		}

		for _, sstMetaOutput := range outputLvl {
			if bytes.Compare(sstMetaOutput.MinKey, maxKey) <= 0 && bytes.Compare(sstMetaOutput.MaxKey, minKey) >= 0 {
				outputResult = append(outputResult, sstMetaOutput.SstFileNum)
			}
		}
	} else {
		inputSstMeta := inputlvl[0]
		for _, sstMetaOutput := range outputLvl {
			if bytes.Compare(sstMetaOutput.MinKey, inputSstMeta.MaxKey) <= 0 && bytes.Compare(sstMetaOutput.MaxKey, inputSstMeta.MinKey) >= 0 {
				outputResult = append(outputResult, sstMetaOutput.SstFileNum)
			}
		}
	}

	return inputResult, outputResult
}
