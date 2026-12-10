package compaction

import (
	"bytes"
	"slices"
	"testing"

	"github.com/ssg2526/shunya/config"
	"github.com/ssg2526/shunya/internal/sstable"
)

const testMaxLevels = 5

// With these settings the level limits are L1 = 4000, L2 = 40000, L3 = 400000, L4 = 4000000 bytes.
func testPicker(t *testing.T) *LevelPicker {
	t.Helper()
	config.ShunyaConfigs = &config.ShunyaDBConfig{
		L0FileThreshold:           4,
		LnSizeThresholdMultiplier: 10,
		SSTableFlushThresholdByte: 1000,
		MaxSSTLevel:               testMaxLevels,
	}
	return NewLevelPicker()
}

func emptyLevels() [][]sstable.SSTableMeta {
	return make([][]sstable.SSTableMeta, testMaxLevels)
}

func meta(num uint64, minKey, maxKey string, size uint32) sstable.SSTableMeta {
	return sstable.SSTableMeta{SstFileNum: num, MinKey: []byte(minKey), MaxKey: []byte(maxKey), SstSize: size}
}

func overlaps(a, b sstable.SSTableMeta) bool {
	return bytes.Compare(a.MinKey, b.MaxKey) <= 0 && bytes.Compare(b.MinKey, a.MaxKey) <= 0
}

// pick turns a panic inside Pick into a test failure instead of killing the test binary.
func pick(t *testing.T, p *LevelPicker, levels [][]sstable.SSTableMeta) (plan *Plan) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Pick panicked: %v", r)
		}
	}()
	return p.Pick(levels)
}

// checkPlan verifies the invariants every leveled plan must hold, whatever files it chose.
func checkPlan(t *testing.T, levels [][]sstable.SSTableMeta, plan *Plan) {
	t.Helper()
	if plan == nil {
		t.Fatal("expected a plan, got nil")
	}
	if plan.OutputLevel != plan.InputLevel+1 {
		t.Fatalf("output level %d is not input level %d + 1", plan.OutputLevel, plan.InputLevel)
	}

	levelOf := map[uint64]int{}
	for lvl, level := range levels {
		for _, m := range level {
			levelOf[m.SstFileNum] = lvl
		}
	}

	seen := map[uint64]bool{}
	var inputs []sstable.SSTableMeta
	checkFiles := func(fileNums []uint64, wantLevel int, kind string) {
		for _, fn := range fileNums {
			if seen[fn] {
				t.Fatalf("file %d appears more than once in plan (inputs %v, outputs %v)", fn, plan.InputFileNums, plan.OutputFileNums)
			}
			seen[fn] = true
			lvl, ok := levelOf[fn]
			if !ok {
				t.Fatalf("%s file %d in plan does not exist in any level", kind, fn)
			}
			if lvl != wantLevel {
				t.Fatalf("%s file %d is in level %d, want level %d", kind, fn, lvl, wantLevel)
			}
		}
	}
	checkFiles(plan.InputFileNums, plan.InputLevel, "input")
	checkFiles(plan.OutputFileNums, plan.OutputLevel, "output")
	for _, m := range levels[plan.InputLevel] {
		if seen[m.SstFileNum] {
			inputs = append(inputs, m)
		}
	}
	if len(inputs) == 0 {
		t.Fatalf("plan has no file from input level %d", plan.InputLevel)
	}

	// L0 files overlap each other; a newer file may only move down if every older file overlapping it moves too
	if plan.InputLevel == 0 {
		l0 := levels[0]
		for i, newer := range l0 {
			if !seen[newer.SstFileNum] {
				continue
			}
			for _, older := range l0[:i] {
				if overlaps(older, newer) && !seen[older.SstFileNum] {
					t.Fatalf("L0 file %d is compacted but older overlapping L0 file %d is left behind", newer.SstFileNum, older.SstFileNum)
				}
			}
		}
	}

	// every output-level file overlapping the inputs' key range must be rewritten, or the output level ends up with overlapping files
	span := sstable.SSTableMeta{MinKey: inputs[0].MinKey, MaxKey: inputs[0].MaxKey}
	for _, m := range inputs[1:] {
		if bytes.Compare(m.MinKey, span.MinKey) < 0 {
			span.MinKey = m.MinKey
		}
		if bytes.Compare(m.MaxKey, span.MaxKey) > 0 {
			span.MaxKey = m.MaxKey
		}
	}
	for _, m := range levels[plan.OutputLevel] {
		if overlaps(m, span) && !seen[m.SstFileNum] {
			t.Fatalf("output-level file %d [%s,%s] overlaps input range [%s,%s] but is not in the plan", m.SstFileNum, m.MinKey, m.MaxKey, span.MinKey, span.MaxKey)
		}
	}
}

func TestPickNothingToDo(t *testing.T) {
	p := testPicker(t)

	if plan := pick(t, p, emptyLevels()); plan != nil {
		t.Fatalf("empty levels: expected nil, got %+v", plan)
	}

	levels := emptyLevels()
	levels[0] = []sstable.SSTableMeta{meta(1, "a", "z", 1000), meta(2, "a", "z", 1000), meta(3, "a", "z", 1000)}
	if plan := pick(t, p, levels); plan != nil {
		t.Fatalf("3 L0 files with threshold 4: expected nil, got %+v", plan)
	}

	levels = emptyLevels()
	levels[1] = []sstable.SSTableMeta{meta(1, "a", "m", 1000), meta(2, "n", "z", 1000)}
	if plan := pick(t, p, levels); plan != nil {
		t.Fatalf("L1 at 2000 of 4000 bytes: expected nil, got %+v", plan)
	}
}

// Flushed L0 files commonly cover the same key range.
func TestPickL0IdenticalRanges(t *testing.T) {
	p := testPicker(t)
	levels := emptyLevels()
	levels[0] = []sstable.SSTableMeta{meta(1, "a", "z", 1000), meta(2, "a", "z", 1000), meta(3, "a", "z", 1000), meta(4, "a", "z", 1000)}

	plan := pick(t, p, levels)
	checkPlan(t, levels, plan)
	if plan.InputLevel != 0 {
		t.Fatalf("expected an L0 compaction, got L%d", plan.InputLevel)
	}
}

func TestPickL0OlderOverlappingFiles(t *testing.T) {
	p := testPicker(t)
	levels := emptyLevels()
	// oldest first: 3 overlaps 1, and 2 overlaps 3 without overlapping 1
	levels[0] = []sstable.SSTableMeta{meta(1, "a", "c", 1000), meta(2, "d", "f", 1000), meta(3, "b", "e", 1000), meta(4, "x", "z", 1000)}

	checkPlan(t, levels, pick(t, p, levels))
}

func TestPickL0OverlappingL1Files(t *testing.T) {
	l0 := []sstable.SSTableMeta{meta(1, "d", "f", 1000), meta(2, "d", "f", 1000), meta(3, "d", "f", 1000), meta(4, "d", "f", 1000)}

	cases := []struct {
		name string
		l1   []sstable.SSTableMeta
	}{
		{"partial left", []sstable.SSTableMeta{meta(10, "a", "e", 1000)}},
		{"partial right", []sstable.SSTableMeta{meta(10, "e", "h", 1000)}},
		{"L1 file encloses L0 range", []sstable.SSTableMeta{meta(10, "a", "z", 1000)}},
		{"L1 file inside L0 range", []sstable.SSTableMeta{meta(10, "e", "e", 1000)}},
		{"touching boundaries", []sstable.SSTableMeta{meta(10, "a", "d", 1000), meta(11, "f", "h", 1000)}},
		{"mixed with disjoint files", []sstable.SSTableMeta{meta(10, "a", "b", 1000), meta(11, "c", "e", 1000), meta(12, "x", "z", 1000)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := testPicker(t)
			levels := emptyLevels()
			levels[0] = l0
			levels[1] = tc.l1
			checkPlan(t, levels, pick(t, p, levels))
		})
	}
}

func TestPickLnIncludesInputFile(t *testing.T) {
	t.Run("empty output level", func(t *testing.T) {
		p := testPicker(t)
		levels := emptyLevels()
		levels[1] = []sstable.SSTableMeta{meta(1, "a", "m", 3000), meta(2, "n", "z", 3000)}

		plan := pick(t, p, levels)
		checkPlan(t, levels, plan)
		if plan.InputLevel != 1 {
			t.Fatalf("expected an L1 compaction, got L%d", plan.InputLevel)
		}
	})

	t.Run("overlapping output files", func(t *testing.T) {
		p := testPicker(t)
		levels := emptyLevels()
		levels[1] = []sstable.SSTableMeta{meta(1, "c", "f", 3000), meta(2, "n", "z", 3000)}
		levels[2] = []sstable.SSTableMeta{meta(10, "a", "d", 1000), meta(11, "e", "e", 1000), meta(13, "g", "m", 1000), meta(14, "o", "p", 1000)}

		checkPlan(t, levels, pick(t, p, levels))
	})
}

// The deepest level has nowhere to compact into.
func TestPickLastLevelOverLimit(t *testing.T) {
	p := testPicker(t)
	levels := emptyLevels()
	last := testMaxLevels - 1
	levels[last] = []sstable.SSTableMeta{meta(1, "a", "z", 1 << 30)}

	plan := pick(t, p, levels)
	if plan != nil && plan.OutputLevel > last {
		t.Fatalf("plan targets level %d, deepest level is %d", plan.OutputLevel, last)
	}
}

func TestPickTombstones(t *testing.T) {
	t.Run("dropped when compacting into the last level", func(t *testing.T) {
		p := testPicker(t)
		levels := emptyLevels()
		levels[testMaxLevels-2] = []sstable.SSTableMeta{meta(1, "a", "z", 1 << 30)}

		plan := pick(t, p, levels)
		checkPlan(t, levels, plan)
		if plan.OutputLevel != testMaxLevels-1 {
			t.Fatalf("expected output level %d, got %d", testMaxLevels-1, plan.OutputLevel)
		}
		if !plan.DropTombstones {
			t.Fatal("compaction into the last level keeps tombstones, so they can never be dropped")
		}
	})

	t.Run("kept when deeper levels have data", func(t *testing.T) {
		p := testPicker(t)
		levels := emptyLevels()
		levels[1] = []sstable.SSTableMeta{meta(1, "a", "z", 5000)}
		levels[3] = []sstable.SSTableMeta{meta(2, "a", "z", 1000)}

		plan := pick(t, p, levels)
		checkPlan(t, levels, plan)
		if plan.DropTombstones {
			t.Fatal("tombstones dropped although level 3 may still hold older versions of the keys")
		}
	})
}

// Agreed design: score every level (L0 by file count, others by size / limit) and pick the highest score.
func TestPickPrefersHighestScore(t *testing.T) {
	p := testPicker(t)
	levels := emptyLevels()
	// L0 score 4/4 = 1.0, L2 score 200000/40000 = 5.0
	levels[0] = []sstable.SSTableMeta{meta(1, "a", "z", 1000), meta(2, "a", "z", 1000), meta(3, "a", "z", 1000), meta(4, "a", "z", 1000)}
	levels[2] = []sstable.SSTableMeta{meta(10, "a", "z", 200000)}

	plan := pick(t, p, levels)
	checkPlan(t, levels, plan)
	if plan.InputLevel != 2 {
		t.Fatalf("expected L2 (score 5.0) over L0 (score 1.0), got L%d", plan.InputLevel)
	}
}

// Pick must not modify the version it is given; readers share those slices.
func TestPickDoesNotModifyLevels(t *testing.T) {
	p := testPicker(t)
	levels := emptyLevels()
	levels[0] = []sstable.SSTableMeta{meta(1, "a", "c", 1000), meta(2, "d", "f", 1000), meta(3, "b", "e", 1000), meta(4, "x", "z", 1000)}
	levels[1] = []sstable.SSTableMeta{meta(10, "a", "d", 1000), meta(11, "e", "z", 1000)}

	before := make([][]sstable.SSTableMeta, len(levels))
	for i := range levels {
		before[i] = slices.Clone(levels[i])
	}
	pick(t, p, levels)
	for i := range levels {
		if !slices.EqualFunc(before[i], levels[i], func(a, b sstable.SSTableMeta) bool {
			return a.SstFileNum == b.SstFileNum && bytes.Equal(a.MinKey, b.MinKey) && bytes.Equal(a.MaxKey, b.MaxKey)
		}) {
			t.Fatalf("level %d changed during Pick", i)
		}
	}
}
