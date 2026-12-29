//go:build linux && (amd64 || arm64)

package classify_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/classify/classifytest"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// pointStage assigns each rule a bit mask of the two points it matches.
func pointStage(t *testing.T, masks ...byte) *classify.Stage {
	t.Helper()
	rules := make([]classify.LineRule, len(masks))
	for idx, mask := range masks {
		for value := range uint32(2) {
			if mask&(1<<value) != 0 {
				rules[idx].Ranges = append(rules[idx].Ranges, classify.LineRange{From: value, To: value})
			}
		}
		if len(rules[idx].Ranges) == 0 {
			rules[idx].Absent = true
		}
	}
	line, err := classify.CompileLine(rules, 2)
	require.NoError(t, err)
	return line.PointStage()
}

// Test_Tree_Exceptions verifies that each kind skips exactly the
// attributes that cannot affect its first matching rule.
func Test_Tree_Exceptions(t *testing.T) {
	nodes := []classify.TreeNode{
		{Parent: -1, Stage: pointStage(t, 1, 2, 2, 2), Ends: []uint32{0, 3}},
		{Parent: 0, Stage: pointStage(t, 0, 3, 1, 0), Ends: []uint32{2}},
		{Parent: 1, Stage: pointStage(t, 0, 2, 0, 0), Ends: []uint32{1}},
		{Parent: 1, Stage: pointStage(t, 0, 0, 0, 0)},
	}
	tree, err := classify.CompileTree(nodes)
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		kind   int
		values []uint32
		want   uint32
		visits []int
	}{
		{"device settles TCP", 2, []uint32{0}, 0, []int{0}},
		{"TCP exception", 2, []uint32{1, 0, 1}, 1, []int{0, 1, 2}},
		{"network fallback", 2, []uint32{1, 0, 0}, 2, []int{0, 1, 2}},
		{"device fallback", 2, []uint32{1, 1, 0}, 3, []int{0, 1, 2}},
		{"UDP ignores TCP", 3, []uint32{1, 0}, 2, []int{0, 1}},
		{"later fragment stops at network", 1, []uint32{1, 1}, 3, []int{0, 1}},
		{"non IP stops at device", 0, []uint32{1}, 3, []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var visits []int
			got, err := tree.Lookup(tc.kind, func(node int) uint32 {
				visits = append(visits, node)
				return tc.values[node]
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.visits, visits)
		})
	}
	require.Equal(t, 2, tree.Stats()[2].Rows)
}

// Test_Tree_UniformContinuation verifies that different candidate sets
// with identical suffix decisions share a row and bypass their parent.
func Test_Tree_UniformContinuation(t *testing.T) {
	tree, err := classify.CompileTree([]classify.TreeNode{
		{Parent: -1, Stage: pointStage(t, 3, 1, 2)},
		{Parent: 0, Stage: pointStage(t, 1, 1, 1), Ends: []uint32{0, 1, 2}},
	})
	require.NoError(t, err)
	require.Zero(t, tree.Stats()[0].Rows)
	require.Equal(t, 1, tree.Stats()[1].Rows)
	got, err := tree.Lookup(1, func(node int) uint32 { require.Equal(t, 1, node); return 1 })
	require.NoError(t, err)
	require.Equal(t, classify.InvalidRule, got)
}

// Test_Tree_InvalidInputs verifies that malformed trees, mismatched
// stages and out-of-domain lookups fail before indexing a table.
func Test_Tree_InvalidInputs(t *testing.T) {
	stage := pointStage(t, 1)
	root := classify.TreeNode{Parent: -1, Stage: stage, Ends: []uint32{0}}
	bounded, err := stage.Before([]bool{true})
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		nodes []classify.TreeNode
	}{
		{"empty tree", nil},
		{"missing stage", []classify.TreeNode{{Parent: -1}}},
		{"cycle", []classify.TreeNode{root, {Parent: 1, Stage: stage}}},
		{"different rule counts", []classify.TreeNode{root, {Parent: 0, Stage: pointStage(t, 1, 2)}}},
		{"unknown rule", []classify.TreeNode{{Parent: -1, Stage: stage, Ends: []uint32{1}}}},
		{"preexisting cutoff", []classify.TreeNode{{Parent: -1, Stage: bounded}}},
		{"root bound", []classify.TreeNode{{Parent: -1, Stage: stage, Before: []bool{true}}}},
		{"short bound", []classify.TreeNode{root, {Parent: 0, Stage: stage, Before: []bool{}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := classify.CompileTree(tc.nodes)
			require.ErrorIs(t, err, classify.ErrInvalidRule)
		})
	}
	tree, err := classify.CompileTree([]classify.TreeNode{root})
	require.NoError(t, err)
	_, err = tree.Lookup(0, nil)
	require.Error(t, err)
	_, err = tree.Lookup(1, nil)
	require.Error(t, err)
	_, err = tree.Lookup(0, func(int) uint32 { return 2 })
	require.Error(t, err)
}

// FuzzTree compares all paths of a branching two-point classifier with
// an ordered scan, including rules with several endpoints.
func FuzzTree(f *testing.F) {
	f.Add([]byte{3, 1, 2, 3, 12, 2, 3, 1, 1, 1})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		count := min(len(data)/5, 64)
		nodes := make([]classify.TreeNode, 4)
		for idx, parent := range []int{-1, 0, 1, 1} {
			masks := make([]byte, count)
			for rule := range count {
				masks[rule] = data[rule*5+idx]
				if data[rule*5+4]&(1<<idx) != 0 {
					nodes[idx].Ends = append(nodes[idx].Ends, uint32(rule))
				}
			}
			nodes[idx].Parent = parent
			nodes[idx].Stage = pointStage(t, masks...)
		}
		tree, err := classify.CompileTree(nodes)
		require.NoError(t, err)
		for kind := range nodes {
			for bits := range 16 {
				value := func(node int) uint32 { return uint32(bits>>node) & 1 }
				want := classify.InvalidRule
				for rule := range count {
					matched := true
					for _, node := range []int{0, 1, kind} {
						matched = matched && data[5*rule+node]&(1<<value(node)) != 0
						if matched && data[5*rule+4]&(1<<node) != 0 {
							want = uint32(rule)
							break
						}
						if node == kind {
							break
						}
					}
					if want != classify.InvalidRule {
						break
					}
				}
				got, err := tree.Lookup(kind, value)
				if err != nil || got != want {
					t.Fatalf("kind %d bits %04b: got %d, %v, want %d", kind, bits, got, err, want)
				}
			}
		}
	})
}

// Test_Tree_SiblingProjections verifies that TCP and UDP can partition
// the same four network classes into different pairs of equivalent rows.
func Test_Tree_SiblingProjections(t *testing.T) {
	network, err := classify.CompileLine([]classify.LineRule{
		{Ranges: []classify.LineRange{{From: 0, To: 1}}},
		{Ranges: []classify.LineRange{{From: 2, To: 3}}},
		{Ranges: []classify.LineRange{{From: 0, To: 0}, {From: 2, To: 2}}},
		{Ranges: []classify.LineRange{{From: 1, To: 1}, {From: 3, To: 3}}},
	}, 4)
	require.NoError(t, err)
	tree, err := classify.CompileTree([]classify.TreeNode{
		{Parent: -1, Stage: network.PointStage()},
		{Parent: 0, Stage: pointStage(t, 1, 1, 0, 0), Ends: []uint32{0, 1}},
		{Parent: 0, Stage: pointStage(t, 0, 0, 1, 1), Ends: []uint32{2, 3}},
	})
	require.NoError(t, err)
	stats := tree.Stats()
	require.Equal(t, 2, stats[1].Rows)
	require.Equal(t, 2, stats[2].Rows)
	for kind, winners := range map[int][]uint32{1: {0, 0, 1, 1}, 2: {2, 3, 2, 3}} {
		for idx, want := range winners {
			got, err := tree.Lookup(kind, func(node int) uint32 {
				if node == 0 {
					return uint32(idx)
				}
				require.Equal(t, kind, node)
				return 0
			})
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
	}
}

// Test_Tree_IndependentBound verifies that a competing wildcard rule
// limits only the matching input on the bounded branch.
func Test_Tree_IndependentBound(t *testing.T) {
	root := pointStage(t, 3, 1, 3, 3)
	ports := pointStage(t, 1, 0, 2, 0)
	tree, err := classify.CompileTree([]classify.TreeNode{
		{Parent: -1, Stage: root, Ends: []uint32{3}},
		{Parent: 0, Stage: ports, Ends: []uint32{0, 2}, Before: []bool{false, true, false, false}},
		{Parent: 0, Stage: ports, Ends: []uint32{0, 2}},
	})
	require.NoError(t, err)
	for _, tc := range []struct {
		kind                int
		network, port, want uint32
	}{
		{1, 0, 0, 0},
		{1, 0, 1, 3},
		{1, 1, 1, 2},
		{2, 0, 1, 2},
	} {
		got, err := tree.Lookup(tc.kind, func(node int) uint32 {
			if node == 0 {
				return tc.network
			}
			return tc.port
		})
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
}

// Test_Tree_CommitPathsBypass verifies that a redundant middle node can
// be skipped while its leaf still distinguishes a match from a miss.
func Test_Tree_CommitPathsBypass(t *testing.T) {
	tree, err := classify.CompileTree([]classify.TreeNode{
		{Parent: -1, Stage: pointStage(t, 1)},
		{Parent: 0, Stage: pointStage(t, 3)},
		{Parent: 1, Stage: pointStage(t, 1), Ends: []uint32{0}},
	})
	require.NoError(t, err)
	memory := layOut(make([]byte, memorySize))
	root := alloc[layout.RuleTable](memory)
	leaf := alloc[layout.ValueTable](memory)
	require.NoError(t, tree.CommitPaths(&memory.Entity, classify.TreePath{
		Kind: 2, Root: root, Name: "ports", Leaf: leaf, LeafName: "flags",
	}))
	defer classify.FreeRuleTable(root)
	defer classify.FreeJoin(leaf)
	require.Zero(t, root.ClassCount)
	require.Equal(t, []uint32{1 << 30, classify.InvalidRule}, classifytest.ClassMap(root))
	require.Equal(t, [][]uint32{{0, classify.InvalidRule}}, classifytest.Table(leaf))
}

// Test_Tree_CommitPathsBounded verifies that the second column sets
// the bound when it beats the first column's inherited winner.
func Test_Tree_CommitPathsBounded(t *testing.T) {
	tree, err := classify.CompileTree([]classify.TreeNode{
		{Parent: -1, Stage: pointStage(t, 3, 3), Ends: []uint32{1}},
		{Parent: 0, Stage: pointStage(t, 2, 0), Ends: []uint32{0}},
	})
	require.NoError(t, err)
	memory := layOut(make([]byte, memorySize))
	root := alloc[layout.RuleTable](memory)
	require.NoError(t, tree.CommitPaths(&memory.Entity, classify.TreePath{
		Kind: 1, Root: root, Name: "flags", Bounded: true,
	}))
	defer classify.FreeRuleTable(root)
	require.EqualValues(t, 1, root.ClassCount)
	require.Equal(t, [][]uint32{{1, 0, 0}, {1, 0, 0}}, classifytest.RuleTable(root))
}

// Test_Tree_CommitPathsRollback verifies that a failure in either
// path releases the whole publication, including any earlier tables.
func Test_Tree_CommitPathsRollback(t *testing.T) {
	tree, err := classify.CompileTree([]classify.TreeNode{
		{Parent: -1, Stage: pointStage(t, 1, 1)},
		{Parent: 0, Stage: pointStage(t, 1, 2), Ends: []uint32{0}},
		{Parent: 1, Stage: pointStage(t, 0, 1), Ends: []uint32{1}},
	})
	require.NoError(t, err)

	// Two map entries and one two-cell row in each root, then one
	// two-cell leaf. Each table needs a context and one extent.
	context := unsafe.Sizeof(layout.MemoryContext{})
	extent := unsafe.Sizeof(layout.ShmVmapExtent{})
	cell := unsafe.Sizeof(uint32(0))
	requests := []uintptr{context, 4 * cell, extent, context, 4 * cell, extent, context, 2 * cell, extent}
	for kept := 0; kept <= len(requests); kept++ {
		memory := layOut(make([]byte, memorySize))
		short := alloc[layout.RuleTable](memory)
		long := alloc[layout.RuleTable](memory)
		leaf := alloc[layout.ValueTable](memory)
		nativetest.LeaveOnly(t, &memory.Allocator, requests[:kept]...)
		free := shmalloc.FreeSize(&memory.Allocator)
		err := tree.CommitPaths(&memory.Entity,
			classify.TreePath{Kind: 1, Root: short, Name: "short"},
			classify.TreePath{Kind: 2, Root: long, Name: "long", Leaf: leaf, LeafName: "leaf"},
		)
		if kept == len(requests) {
			require.NoError(t, err)
			require.Equal(t, [][]uint32{{1, classify.InvalidRule}}, classifytest.Table(leaf))
			classify.FreeJoin(leaf)
			classify.FreeRuleTable(long)
			classify.FreeRuleTable(short)
		} else {
			require.ErrorIs(t, err, shmalloc.ErrNoMemory, "after %d allocations", kept)
		}
		requireZeroed(t, short, "the short path")
		requireZeroed(t, long, "the long path")
		requireZeroed(t, leaf, "the leaf")
		require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
		require.True(t, memory.Entity.MemoryContext.FirstChild.IsNil())
	}
}

// Test_Tree_CommitPathsInvalid verifies that rejecting a mismatched
// path leaves a previously published table unchanged.
func Test_Tree_CommitPathsInvalid(t *testing.T) {
	tree, err := classify.CompileTree([]classify.TreeNode{
		{Parent: -1, Stage: pointStage(t, 1)},
		{Parent: 0, Stage: pointStage(t, 1)},
		{Parent: 1, Stage: pointStage(t, 1), Ends: []uint32{0}},
	})
	require.NoError(t, err)
	memory := layOut(make([]byte, memorySize))
	root := alloc[layout.RuleTable](memory)
	leaf := alloc[layout.ValueTable](memory)
	for _, path := range []classify.TreePath{
		{Kind: 0, Root: root},
		{Kind: 1},
		{Kind: 1, Root: root, Leaf: leaf},
		{Kind: 2, Root: root},
		{Kind: 2, Root: root, Leaf: leaf, Bounded: true},
		{Kind: 3, Root: root},
	} {
		require.ErrorIs(t, tree.CommitPaths(&memory.Entity, path), classify.ErrInvalidRule)
	}
	path := classify.TreePath{Kind: 2, Root: root, Name: "ports", Leaf: leaf, LeafName: "flags"}
	duplicate := path
	duplicate.Root = alloc[layout.RuleTable](memory)
	require.ErrorIs(t, tree.CommitPaths(&memory.Entity, path, duplicate), classify.ErrInvalidRule)
	duplicate = path
	duplicate.Leaf = alloc[layout.ValueTable](memory)
	require.ErrorIs(t, tree.CommitPaths(&memory.Entity, path, duplicate), classify.ErrInvalidRule)
	requireZeroed(t, root, "the duplicated root")
	requireZeroed(t, leaf, "the duplicated leaf")
	require.NoError(t, tree.CommitPaths(&memory.Entity, path))
	defer classify.FreeRuleTable(root)
	defer classify.FreeJoin(leaf)
	require.ErrorIs(t, tree.CommitPaths(&memory.Entity, path), classify.ErrInvalidRule)
	require.Equal(t, [][]uint32{{0, classify.InvalidRule}}, classifytest.Table(leaf))
}
