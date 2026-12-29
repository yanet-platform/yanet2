//go:build linux && (amd64 || arm64)

package classify_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/classify/classifytest"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Test_IntersectClasses_AbsentPaths verifies that only paths present
// in the configuration contribute to class equivalence.
func Test_IntersectClasses_AbsentPaths(t *testing.T) {
	first := []uint32{1, 0, 1, 1, 0}
	second := []uint32{2, 2, 2, 3, 2}
	got := classify.IntersectClasses(nil, first, nil, second, nil)
	require.Equal(t, []uint32{0, 1, 0, 3, 1}, got)
	require.Empty(t, classify.IntersectClasses(nil, nil))
}

// Test_ColumnRepresentatives_Splits verifies that columns which first
// differed in an earlier row stay distinct when both change to the same
// value in a later row.
func Test_ColumnRepresentatives_Splits(t *testing.T) {
	left, err := classify.CompileLine([]classify.LineRule{
		{Ranges: []classify.LineRange{{From: 0, To: 0}}},
		{Ranges: []classify.LineRange{{From: 1, To: 1}}},
	}, 2)
	require.NoError(t, err)
	right, err := classify.CompileLine([]classify.LineRule{
		{Ranges: []classify.LineRange{{From: 1, To: 1}, {From: 3, To: 3}, {From: 5, To: 5}}},
		{Ranges: []classify.LineRange{{From: 2, To: 5}}},
	}, 6)
	require.NoError(t, err)
	memory := layOut(make([]byte, memorySize))
	table := alloc[layout.ValueTable](memory)
	_, err = left.PointStage().Join(right.PointStage(), table, &memory.Entity, "joint")
	require.NoError(t, err)
	defer classify.FreeJoin(table)

	want := []uint32{0, 1, 2, 3, 2, 3}
	require.Equal(t, want, classify.ColumnRepresentatives(table, nil))
	_, columns := classify.MergeJoint(table, nil)
	require.Equal(t, want, columns)
}

// Test_MergeJoint_PreservesSplitRows verifies that merging both axes
// preserves every output even when the new stride moves extent boundaries.
func Test_MergeJoint_PreservesSplitRows(t *testing.T) {
	line := pointLine(t, 300)
	memory := layOut(make([]byte, memorySize))
	memory.SplitAt(4096)
	table := alloc[layout.ValueTable](memory)
	free := shmalloc.FreeSize(&memory.Allocator)
	stage, err := line.Stage().Join(line.Stage(), table, &memory.Entity, "joint")
	require.NoError(t, err)
	original := classifytest.Table(table)
	require.Greater(t, extentCount(&table.Values), 1)

	// Drop every tenth diagonal distinction, retaining the empty class.
	outputs := make([]uint32, stage.MaxValue()+1)
	for idx := range outputs {
		if idx%10 != 0 {
			outputs[idx] = uint32(idx)
		}
	}
	rows, columns := classify.MergeJoint(table, outputs)
	require.EqualValues(t, 271, table.VDim)
	require.EqualValues(t, 271, table.HDim)
	require.EqualValues(t, 271*271, table.Values.ElemLen)
	compact := classifytest.Table(table)
	for row, values := range original {
		for column, value := range values {
			if got, want := compact[rows[row]][columns[column]], outputs[value]; got != want {
				t.Fatalf("cell (%d, %d) = %d, want %d", row, column, got, want)
			}
		}
	}
	classify.FreeJoin(table)
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
}

// Test_ProjectColumns verifies that direct answers agree with both joins
// in every context, including rows crossing extent boundaries.
func Test_ProjectColumns(t *testing.T) {
	line := pointLine(t, 300)
	memory := layOut(make([]byte, memorySize))
	memory.SplitAt(4096)
	pairs := alloc[layout.ValueTable](memory)
	outer := alloc[layout.ValueTable](memory)
	table := alloc[layout.ValueTable](memory)
	free := shmalloc.FreeSize(&memory.Allocator)
	stage, err := line.Stage().Join(line.Stage(), pairs, &memory.Entity, "pairs")
	require.NoError(t, err)
	_, err = line.Stage().Join(stage, outer, &memory.Entity, "outer")
	require.NoError(t, err)
	require.NoError(t, classify.ProjectColumns(pairs, outer, table, &memory.Entity, "direct"))
	require.Greater(t, extentCount(&table.Values), 1)
	networks := classifytest.Table(pairs)
	contexts := classifytest.Table(outer)
	var mixed bool
	for idx, row := range classifytest.Table(table) {
		var direct uint32
		for column, actual := range row[1:] {
			want := contexts[idx][networks[0][column]]
			for _, network := range networks[1:] {
				if contexts[idx][network[column]] != want {
					want = ^uint32(0)
					break
				}
			}
			if want != ^uint32(0) {
				direct++
			}
			if actual != want {
				t.Fatalf("context %d column %d got %d, want %d", idx, column, actual, want)
			}
		}
		require.Equal(t, direct, row[0])
		mixed = mixed || direct > 0 && direct < pairs.HDim
	}
	require.True(t, mixed)
	classify.FreeJoin(table)
	classify.FreeJoin(outer)
	classify.FreeJoin(pairs)
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
}
