//go:build linux && (amd64 || arm64)

package lpm_test

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const testBudget = 1 << 20

// classes selects an explicit set, including the empty set.
func classes(values ...uint32) lpm.ClassSet {
	return lpm.ClassSet{Classes: values}
}

// classLookup walks the published slots using the compiler's key layout.
func classLookup(t *testing.T, tree *lpm.ClassTree, classes ...uint32) uint32 {
	t.Helper()
	var key uint64
	for idx, class := range classes {
		key |= uint64(class) << tree.Shifts[idx]
	}
	page := uint32(0)
	for remaining := tree.KeySize; remaining > 0; remaining-- {
		slot := tree.Pages[page].Values[byte(key>>(8*(remaining-1)))]
		if slot&1 != 0 {
			return slot >> 1
		}
		require.Greater(t, slot>>1, page)
		page = slot >> 1
	}
	t.Fatal("lookup exhausted the key without reaching a leaf")
	return 0
}

// Test_CompileClasses_OverlappingRules verifies that a packed key gives
// the same first match as a linear scan for every valid tuple, including
// a pair of alternatives with the same priority.
func Test_CompileClasses_OverlappingRules(t *testing.T) {
	all := lpm.ClassSet{All: true}
	fields := []lpm.Dimension{
		{Count: 257, Matches: []lpm.ClassSet{classes(0, 256), classes(255, 1), all, all, classes(0, 3), classes(0)}},
		{Count: 3, Matches: []lpm.ClassSet{all, classes(2), classes(1), all, classes(1), all}},
		{Count: 1, Matches: []lpm.ClassSet{all, all, classes(0), classes(), all, all}},
		{Count: 5, Matches: []lpm.ClassSet{classes(1), all, classes(1, 2), all, all, classes(0, 1, 3)}},
	}
	values := []uint32{3, 1, 2, 0, 1, 5}
	tree, err := lpm.CompileClasses(fields, values, testBudget)
	require.NoError(t, err)
	require.Equal(t, uint8(2), tree.KeySize)
	require.Equal(t, []uint8{0, 12, 0, 9}, tree.Shifts)
	repeated, err := lpm.CompileClasses(fields, values, testBudget)
	require.NoError(t, err)
	require.Equal(t, tree, repeated)
	checkPages(t, tree, values)

	for first := range fields[0].Count {
		for second := range fields[1].Count {
			for last := range fields[3].Count {
				key := []uint32{first, second, 0, last}
				winner := lpm.InvalidValue
				for idx, value := range values {
					match := true
					for axis, class := range key {
						set := fields[axis].Matches[idx]
						if !set.All && !slices.Contains(set.Classes, class) {
							match = false
						}
					}
					if match {
						winner = min(winner, value)
					}
				}
				require.Equal(t, winner, classLookup(t, tree, key...), "tuple %v", key)
			}
		}
	}
}

// Test_CompileClasses_ConstantPrefix verifies that a constant answer
// survives collapse at a byte boundary, even for nonzero first bytes.
func Test_CompileClasses_ConstantPrefix(t *testing.T) {
	for _, count := range []uint32{1, 256, 65536} {
		tree, err := lpm.CompileClasses([]lpm.Dimension{{Count: count, Matches: []lpm.ClassSet{{All: true}}}}, []uint32{0}, testBudget)
		require.NoError(t, err)
		require.Len(t, tree.Pages, 1)
		require.Zero(t, classLookup(t, tree, count-1))
	}
}

// Test_CompileClasses_SharedSuffix verifies that a wildcard over four
// bytes shares all suffix pages while each step still consumes one byte.
func Test_CompileClasses_SharedSuffix(t *testing.T) {
	fields := []lpm.Dimension{
		{Count: math.MaxUint32, Matches: []lpm.ClassSet{{All: true}}},
		{Count: math.MaxUint32, Matches: []lpm.ClassSet{classes(0x12345678)}},
	}
	tree, err := lpm.CompileClasses(fields, []uint32{17}, testBudget)
	require.NoError(t, err)
	require.Equal(t, uint8(8), tree.KeySize)
	require.Len(t, tree.Pages, 8)
	checkPages(t, tree, []uint32{17})
	require.Equal(t, uint32(17), classLookup(t, tree, 0xdeadbeef, 0x12345678))
	require.Equal(t, lpm.InvalidValue, classLookup(t, tree, 0, 0x12345679))
}

// Test_CompileClasses_RejectsInvalidInput verifies that invalid classes,
// reserved rule numbers and overflowing keys cannot reach the dataplane.
func Test_CompileClasses_RejectsInvalidInput(t *testing.T) {
	wide := lpm.Dimension{Count: math.MaxUint32, Matches: []lpm.ClassSet{{All: true}}}
	for _, tc := range []struct {
		name   string
		fields []lpm.Dimension
		value  uint32
	}{
		{name: "empty domain", fields: []lpm.Dimension{{Matches: []lpm.ClassSet{{All: true}}}}},
		{name: "missing rule", fields: []lpm.Dimension{{Count: 1}}},
		{name: "unknown class", fields: []lpm.Dimension{{Count: 1, Matches: []lpm.ClassSet{classes(1)}}}},
		{name: "ambiguous wildcard", fields: []lpm.Dimension{{Count: 2, Matches: []lpm.ClassSet{{All: true, Classes: []uint32{0}}}}}},
		{name: "reserved miss", value: lpm.InvalidValue},
		{name: "65 bits", fields: []lpm.Dimension{wide, wide, {Count: 2, Matches: []lpm.ClassSet{{All: true}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := lpm.CompileClasses(tc.fields, []uint32{tc.value}, testBudget)
			require.Error(t, err)
			require.Nil(t, tree)
		})
	}
}

// Test_CompileClasses_EqualPages verifies that many identical input pages
// share one child and preserve the exceptions at every parent index.
func Test_CompileClasses_EqualPages(t *testing.T) {
	classes := make([]uint32, 256)
	for idx := range classes {
		classes[idx] = uint32(idx)<<8 | 7
	}
	field := lpm.Dimension{Count: 65536, Matches: []lpm.ClassSet{{Classes: classes}}}
	tree, err := lpm.CompileClasses([]lpm.Dimension{field}, []uint32{9}, testBudget)
	require.NoError(t, err)
	require.Len(t, tree.Pages, 2)
	for _, class := range classes {
		require.Equal(t, uint32(9), classLookup(t, tree, class))
		require.Equal(t, lpm.InvalidValue, classLookup(t, tree, class-1))
	}
}

// checkPages verifies the complete page walk, including unused class codes.
func checkPages(t *testing.T, tree *lpm.ClassTree, values []uint32) {
	t.Helper()
	depth := make([]int, len(tree.Pages))
	depth[0] = 1
	for idx := range tree.Pages {
		require.Positive(t, depth[idx])
		require.LessOrEqual(t, depth[idx], int(tree.KeySize))
		for _, slot := range tree.Pages[idx].Values {
			if slot&1 != 0 {
				require.True(t, slot>>1 == lpm.InvalidValue || slices.Contains(values, slot>>1))
				continue
			}
			child := int(slot >> 1)
			require.Greater(t, child, idx)
			require.Less(t, child, len(tree.Pages))
			depth[child] = max(depth[child], depth[idx]+1)
		}
	}
}

// Test_CompileClasses_Budget verifies that scratch pages are reused
// across classes and a smaller budget gives a repeatable resource error.
func Test_CompileClasses_Budget(t *testing.T) {
	first := lpm.Dimension{Count: 128}
	last := lpm.Dimension{Count: 65536}
	var values []uint32
	for idx := range uint32(128) {
		first.Matches = append(first.Matches, classes(idx))
		last.Matches = append(last.Matches, classes(idx<<8|7))
		values = append(values, idx)
	}
	for range 3 {
		fields := []lpm.Dimension{first, last}
		tree, err := lpm.CompileClasses(fields, values, 128<<10)
		require.ErrorIs(t, err, shmalloc.ErrNoMemory)
		require.Nil(t, tree)
		tree, err = lpm.CompileClasses(fields, values, 600<<10)
		require.NoError(t, err)
		require.Len(t, tree.Pages, 257)
		for idx := range uint32(128) {
			require.Equal(t, idx, classLookup(t, tree, idx, idx<<8|7))
			require.Equal(t, lpm.InvalidValue, classLookup(t, tree, idx, idx<<8|8))
		}
	}
}

// Test_CompileClasses_ColumnBudget verifies that the class index counts
// against the budget even when every column shares the same suffix.
func Test_CompileClasses_ColumnBudget(t *testing.T) {
	columns := make([]uint32, 4096)
	for idx := range columns {
		columns[idx] = uint32(idx)
	}
	fields := []lpm.Dimension{
		{Count: 4096, Matches: []lpm.ClassSet{{Classes: columns}}},
		{Count: 4096, Matches: []lpm.ClassSet{{All: true}}},
	}
	tree, err := lpm.CompileClasses(fields, []uint32{1}, 48<<10)
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	require.Nil(t, tree)
}
