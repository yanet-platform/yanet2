//go:build linux && (amd64 || arm64)

package classify_test

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/classify/classifytest"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// requireJoinMatchesReference joins two stages into a table of the
// memory's entity and requires the table committed and the joint stage,
// its rule pairs and the order of every pair's classes included, to equal
// the join built cell by cell. It returns the table.
func requireJoinMatchesReference(t *testing.T, memory *testMemory, left, right *classify.Stage) *layout.ValueTable {
	t.Helper()
	table := alloc[layout.ValueTable](memory)
	joint, err := left.Join(right, table, &memory.Entity, "joint")
	require.NoError(t, err)

	want := joinReference(left, right)
	require.Equal(t, want.Table, classifytest.Table(table), "the table")
	require.Equal(t, want.RuleGroups, joint.RuleGroups(), "the pair of every rule")
	require.Equal(t, want.Groups, stageGroups(joint), "the classes of every pair")
	require.Equal(t, want.MaxValue, joint.MaxValue(), "the largest class")
	return table
}

// Test_Join_MatchesReference verifies that a join of the stages of
// random rulesets, over groups small, large, empty and whole, equals the
// join built cell by cell.
func Test_Join_MatchesReference(t *testing.T) {
	for seed := range uint64(64) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			count := rand.New(rand.NewPCG(seed, 13)).IntN(40)
			lines, err := classify.CompileLine(randomLineRules(seed, count, 0x100), 0x100)
			require.NoError(t, err)
			devices, err := classify.CompileDevice(randomDeviceRules(seed, count))
			require.NoError(t, err)
			memory := layOut(make([]byte, memorySize))
			attr := alloc[layout.ClassifyAttrNet6](memory)
			nets, err := classify.CompileNet6(randomNet6Rules(seed, count), attr, &memory.Entity, "net6")
			require.NoError(t, err)
			defer classify.FreeNet6(attr)
			requireJoinMatchesReference(t, layOut(make([]byte, memorySize)), lines.Stage(), devices.Stage())
			requireJoinMatchesReference(t, layOut(make([]byte, memorySize)), devices.Stage(), nets.Stage())
		})
	}
}

// pointLine compiles a line whose given count of rules each take a point of
// their own, one point more than they take, so it has a class for each of
// their points and one for the point no rule takes.
func pointLine(t *testing.T, count int) *classify.Line {
	t.Helper()
	rules := make([]classify.LineRule, count)
	for idx := range rules {
		rules[idx] = classify.LineRule{Ranges: []classify.LineRange{{From: uint32(idx), To: uint32(idx)}}}
	}
	line, err := classify.CompileLine(rules, uint32(count)+1)
	require.NoError(t, err)
	return line
}

// Test_Join_SplitTableMatchesReference verifies that a join whose cells
// split into extents, with rows crossing their bounds, equals the join
// built cell by cell.
//
// The join of a line of 300 single points with itself holds 301 by 301 cells,
// 89 pages of 4 KiB. They split into extents of 64, 16, 8 and 1 pages,
// and the rows of 1204 bytes divide no page, so a row crosses every bound.
func Test_Join_SplitTableMatchesReference(t *testing.T) {
	line := pointLine(t, 300)
	memory := layOut(make([]byte, memorySize))
	memory.SplitAt(4096)

	table := requireJoinMatchesReference(t, memory, line.Stage(), line.Stage())
	require.Equal(t, 4, extentCount(&table.Values), "the extents of the table")
}

// Test_Join_RefusesStagesOfOtherRuleCounts verifies that stages grouping
// different counts of rules are refused as invalid before the table is
// allocated.
func Test_Join_RefusesStagesOfOtherRuleCounts(t *testing.T) {
	left, err := classify.CompileDevice(randomDeviceRules(1, 3))
	require.NoError(t, err)
	right, err := classify.CompileDevice(randomDeviceRules(1, 4))
	require.NoError(t, err)
	memory := layOut(make([]byte, memorySize))
	table := alloc[layout.ValueTable](memory)
	free := shmalloc.FreeSize(&memory.Allocator)

	_, err = left.Stage().Join(right.Stage(), table, &memory.Entity, "joint")
	require.ErrorIs(t, err, classify.ErrInvalidRule)
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator), "the allocator's free bytes")
}

// Test_Join_ZeroStagesJoinAsEmpty verifies that zero stages join as
// stages of no rules over one value: one cell of one class.
func Test_Join_ZeroStagesJoinAsEmpty(t *testing.T) {
	memory := layOut(make([]byte, memorySize))
	table := alloc[layout.ValueTable](memory)
	free := shmalloc.FreeSize(&memory.Allocator)
	joint, err := (&classify.Stage{}).Join(&classify.Stage{}, table, &memory.Entity, "joint")
	require.NoError(t, err)

	require.Equal(t, [][]uint32{{0}}, classifytest.Table(table), "the table")
	require.Zero(t, joint.GroupCount(), "the joint's pairs")
	require.Zero(t, joint.MaxValue(), "the joint's largest class")

	require.False(t, memory.Entity.MemoryContext.FirstChild.IsNil())
	classify.BindJoint(table).Release(&memory.Entity.MemoryContext)
	require.True(t, table.MemoryContext.IsNil())
	require.True(t, memory.Entity.MemoryContext.FirstChild.IsNil())
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
}

// collidingPairs are pairs whose pair hashes xor to zero, found by
// Gaussian elimination over the hashes of pairs 0 to 32.
var collidingPairs = []int{1, 3, 4, 5, 8, 11, 15, 16, 18, 19, 24, 25, 27}

// collidingLines compiles two lines of one ruleset whose rules are its
// pairs: on the nested one the colliding pairs' rules cover nested
// ranges from the first point, every other rule a point of its own, and
// the last point stays uncovered; on the other every rule covers the
// whole line. The set of the colliding pairs and the empty set hash
// alike.
func collidingLines(t *testing.T) (nested, whole *classify.Line) {
	t.Helper()
	nestedRules := make([]classify.LineRule, collidingPairs[len(collidingPairs)-1]+1)
	wholeRules := make([]classify.LineRule, len(nestedRules))
	for rule := range nestedRules {
		point := 0x40 + uint32(rule)
		nestedRules[rule] = classify.LineRule{Ranges: []classify.LineRange{{From: point, To: point}}}
		wholeRules[rule] = classify.LineRule{Ranges: []classify.LineRange{{From: 0, To: 0xff}}}
	}
	for depth, rule := range collidingPairs {
		nestedRules[rule] = classify.LineRule{Ranges: []classify.LineRange{{From: 0, To: uint32(depth)}}}
	}
	nested, err := classify.CompileLine(nestedRules, 0x100)
	require.NoError(t, err)
	whole, err = classify.CompileLine(wholeRules, 0x100)
	require.NoError(t, err)
	return nested, whole
}

// Test_Join_TellsHashAlikePairSetsApart verifies that a join whose
// classes or column terms are pair sets hashing alike, the colliding
// pairs' set and the empty one, equals the join built cell by cell.
func Test_Join_TellsHashAlikePairSetsApart(t *testing.T) {
	nested, whole := collidingLines(t)
	cases := []struct {
		name        string
		left, right *classify.Line
	}{
		{name: "classes of the rows", left: nested, right: whole},
		{name: "terms of the columns", left: whole, right: nested},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireJoinMatchesReference(t, layOut(make([]byte, memorySize)), tc.left.Stage(), tc.right.Stage())
		})
	}
}

// splitLines compiles two lines of one ruleset over domains of the given
// points: a first rule matching each side's cover, the whole domain
// spelled out when it is empty, then a rule per point of each side,
// absent from the other, so every point is a class of its own.
func splitLines(t *testing.T, leftPoints, rightPoints uint32, leftCover, rightCover []classify.LineRange) (*classify.Line, *classify.Line) {
	t.Helper()
	if leftCover == nil {
		leftCover = []classify.LineRange{{From: 0, To: leftPoints - 1}}
	}
	if rightCover == nil {
		rightCover = []classify.LineRange{{From: 0, To: rightPoints - 1}}
	}
	count := 1 + int(leftPoints) + int(rightPoints)
	leftRules := make([]classify.LineRule, count)
	rightRules := make([]classify.LineRule, count)
	leftRules[0], rightRules[0] = classify.LineRule{Ranges: leftCover}, classify.LineRule{Ranges: rightCover}
	for point := range leftPoints {
		leftRules[1+point] = classify.LineRule{Ranges: []classify.LineRange{{From: point, To: point}}}
		rightRules[1+point] = classify.LineRule{Absent: true}
	}
	for point := range rightPoints {
		leftRules[1+leftPoints+point] = classify.LineRule{Absent: true}
		rightRules[1+leftPoints+point] = classify.LineRule{Ranges: []classify.LineRange{{From: point, To: point}}}
	}
	left, err := classify.CompileLine(leftRules, leftPoints)
	require.NoError(t, err)
	right, err := classify.CompileLine(rightRules, rightPoints)
	require.NoError(t, err)
	return left, right
}

// Test_Join_ExhaustedLeavesTableZeroed verifies that a join refused any
// of its allocations fails as exhausted, leaves the table zeroed and
// gives the allocator back every byte it took.
func Test_Join_ExhaustedLeavesTableZeroed(t *testing.T) {
	left, right := splitLines(t, 3, 5, nil, nil)
	context := unsafe.Sizeof(layout.MemoryContext{})
	cases := []struct {
		name string
		// kept are the requests the allocator's free blocks serve.
		kept []uintptr
	}{
		{name: "no room for the memory context"},
		{name: "no room for the cells", kept: []uintptr{context}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := layOut(make([]byte, memorySize))
			table := alloc[layout.ValueTable](memory)
			nativetest.LeaveOnly(t, &memory.Allocator, tc.kept...)
			free := shmalloc.FreeSize(&memory.Allocator)

			_, err := left.Stage().Join(right.Stage(), table, &memory.Entity, "joint")
			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			requireZeroed(t, table, "the table")
			require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator), "the allocator's free bytes")
			require.True(t, memory.Entity.MemoryContext.FirstChild.IsNil(), "the table's memory context is unlinked")
		})
	}
}

// fuzzDeviceRules reads count device rules from data: a byte per rule,
// its low bits the count of its devices and its top bit an absent rule,
// then a byte per device; it reads zeros past the end of data.
func fuzzDeviceRules(data []byte, count int) ([]classify.DeviceRule, []byte) {
	next := func() byte {
		if len(data) == 0 {
			return 0
		}
		value := data[0]
		data = data[1:]
		return value
	}
	rules := make([]classify.DeviceRule, count)
	for idx := range rules {
		head := next()
		rules[idx].Absent = head&0x80 != 0
		for range head % 5 {
			rules[idx].IDs = append(rules[idx].IDs, uint32(next()%24))
		}
	}
	return rules, data
}

// FuzzJoin verifies that the stages of any two device rulesets join to
// the join built cell by cell.
func FuzzJoin(f *testing.F) {
	f.Add([]byte{4, 2, 1, 2, 0, 1, 7, 3, 1, 2, 3, 0x81, 5, 1, 9, 0, 2, 4, 4})
	f.Add([]byte{3, 1, 0, 4, 1, 2, 3, 4, 0x80, 1, 5, 0, 1, 6})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 {
			return
		}
		count := int(data[0]) % 32
		leftRules, rest := fuzzDeviceRules(data[1:], count)
		rightRules, _ := fuzzDeviceRules(rest, count)
		left, err := classify.CompileDevice(leftRules)
		require.NoError(t, err)
		right, err := classify.CompileDevice(rightRules)
		require.NoError(t, err)
		requireJoinMatchesReference(t, layOut(make([]byte, memorySize)), left.Stage(), right.Stage())
	})
}

// sharedLeftLines compiles two lines of one ruleset whose pairs all share
// one left group of the given rows, each pair with right points of its own.
//
// A rule per pair matches the first half of the left points and a pair of
// right points of its own; a rule per left point, absent on the right,
// makes every left point a class of its own. The group covers exactly
// half of the left points, so the join keeps it as its rows rather than
// its complement, and the row index really lists them.
func sharedLeftLines(t *testing.T, rows uint32, pairs int) (*classify.Line, *classify.Line) {
	t.Helper()
	const columns = 128
	leftRules := make([]classify.LineRule, 0, pairs+2*int(rows))
	rightRules := make([]classify.LineRule, 0, cap(leftRules))
	for first := uint32(0); len(leftRules) < pairs; first++ {
		for second := first + 1; second < columns && len(leftRules) < pairs; second++ {
			leftRules = append(leftRules, classify.LineRule{Ranges: []classify.LineRange{{From: 0, To: rows - 1}}})
			rightRules = append(rightRules, classify.LineRule{Ranges: []classify.LineRange{{From: first, To: first}, {From: second, To: second}}})
		}
	}
	for point := range 2 * rows {
		leftRules = append(leftRules, classify.LineRule{Ranges: []classify.LineRange{{From: point, To: point}}})
		rightRules = append(rightRules, classify.LineRule{Absent: true})
	}
	left, err := classify.CompileLine(leftRules, 2*rows)
	require.NoError(t, err)
	right, err := classify.CompileLine(rightRules, columns)
	require.NoError(t, err)
	return left, right
}

// Test_Join_ManyDistinctKeys verifies that a large key survives the
// addition of thousands of smaller keys and a later lookup of the first.
func Test_Join_ManyDistinctKeys(t *testing.T) {
	const count = 4100
	left, right := make([]classify.LineRule, count), make([]classify.LineRule, count)
	for idx := range left {
		point := uint32(idx + 1)
		left[idx].Ranges = []classify.LineRange{{From: 0, To: 0}, {From: point, To: point}, {From: count + 1, To: count + 1}}
		right[idx].Ranges = []classify.LineRange{{From: 0, To: 0}}
	}
	rows, err := classify.CompileLine(left, count+2)
	require.NoError(t, err)
	column, err := classify.CompileLine(right, 1)
	require.NoError(t, err)
	memory := layOut(make([]byte, memorySize))
	table := alloc[layout.ValueTable](memory)
	stage, err := rows.PointStage().Join(column.Stage(), table, &memory.Entity, "joint")
	require.NoError(t, err)
	defer classify.FreeJoin(table)

	cells := classifytest.Table(table)
	require.Equal(t, cells[0], cells[count+1])
	for idx, group := range stage.RuleGroups() {
		require.Equal(t, []uint32{0, uint32(idx + 1)}, stage.Group(group))
	}
}

// Test_Join_ScratchDoesNotGrowWithPairsSharingLeftGroup verifies that a
// join's heap stays within 4x when its pairs sharing one left group grow.
func Test_Join_ScratchDoesNotGrowWithPairsSharingLeftGroup(t *testing.T) {
	const rows = 4096
	allocated := func(pairs int) uint64 {
		left, right := sharedLeftLines(t, rows, pairs)
		memory := layOut(make([]byte, memorySize))
		table := alloc[layout.ValueTable](memory)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, err := left.Stage().Join(right.Stage(), table, &memory.Entity, "joint")
		runtime.ReadMemStats(&after)
		require.NoError(t, err)
		return after.TotalAlloc - before.TotalAlloc
	}
	few, many := allocated(8), allocated(2000)
	require.Less(t, many, 4*few, "the heap of a join of 2000 pairs against one of 8")
}
