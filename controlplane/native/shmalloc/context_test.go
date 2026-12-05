//go:build linux && (amd64 || arm64)

package shmalloc_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Test_ContextFreeLocked_IgnoresNoBlock verifies that a free of no block
// under the allocator's lock leaves the allocator and the context's
// counters as they were.
func Test_ContextFreeLocked_IgnoresNoBlock(t *testing.T) {
	type memory struct {
		Allocator layout.BlockAllocator
		Context   layout.MemoryContext
	}
	zones := new(memory)
	shmalloc.Init(&zones.Allocator)
	shmalloc.ContextInit(&zones.Context, "root", &zones.Allocator)
	image := unsafe.Slice((*byte)(unsafe.Pointer(zones)), unsafe.Sizeof(*zones))
	want := bytes.Clone(image)

	shmalloc.Lock(&zones.Allocator)
	shmalloc.ContextFreeLocked(&zones.Context, nil, 64)
	shmalloc.Unlock(&zones.Allocator)

	require.Equal(t, want, image)
}

// contextTree is a root context with children made under it, and spare
// contexts for grandchildren, from one allocator.
//
// The allocator and every context share one buffer, as in shared memory,
// so their offset pointers never cross from one Go allocation to another.
type contextTree struct {
	Allocator *layout.BlockAllocator
	Root      *layout.MemoryContext
	Children  []layout.MemoryContext
	Spare     []layout.MemoryContext
}

// newContextTree returns a root with count children made in index order,
// so the last made comes first in the root's list, and spare contexts not
// yet made.
func newContextTree(count, spare int) *contextTree {
	allocatorSize := (unsafe.Sizeof(layout.BlockAllocator{}) + 63) &^ 63
	contextSize := unsafe.Sizeof(layout.MemoryContext{})
	size := allocatorSize + uintptr(1+count+spare)*contextSize
	base := unsafe.Pointer(unsafe.SliceData(make([]uint64, (size+7)/8)))
	contexts := unsafe.Slice((*layout.MemoryContext)(unsafe.Add(base, allocatorSize)), 1+count+spare)
	tree := &contextTree{
		Allocator: (*layout.BlockAllocator)(base),
		Root:      &contexts[0],
		Children:  contexts[1 : 1+count],
		Spare:     contexts[1+count:],
	}
	shmalloc.Init(tree.Allocator)
	shmalloc.ContextInit(tree.Root, "root", tree.Allocator)
	for idx := range tree.Children {
		shmalloc.ContextInitFrom(&tree.Children[idx], tree.Root, fmt.Sprintf("child%d", idx))
	}
	return tree
}

// childrenOf returns the children of a context in list order.
func childrenOf(context *layout.MemoryContext) []*layout.MemoryContext {
	var children []*layout.MemoryContext
	for child := context.FirstChild.Get(); child != nil; child = child.NextSibling.Get() {
		children = append(children, child)
	}
	return children
}

// isZeroed reports whether every byte of the context is zero.
func isZeroed(context *layout.MemoryContext) bool {
	image := unsafe.Slice((*byte)(unsafe.Pointer(context)), unsafe.Sizeof(*context))
	return bytes.Count(image, []byte{0}) == len(image)
}

// Test_ContextFiniMany_KeepsOtherChildrenInOrder verifies that finalising
// the first, the last and middle children of a root leaves the root's other
// children linked to it in their order.
func Test_ContextFiniMany_KeepsOtherChildrenInOrder(t *testing.T) {
	tree := newContextTree(6, 0)
	children := tree.Children

	shmalloc.ContextFiniMany([]*layout.MemoryContext{&children[5], &children[0], &children[3], &children[2]})

	require.Equal(t, []*layout.MemoryContext{&children[4], &children[1]}, childrenOf(tree.Root))
	for _, idx := range []int{4, 1} {
		require.Equal(t, tree.Root, children[idx].Parent.Get(), "child %d", idx)
		require.Equal(t, tree.Allocator, children[idx].BlockAllocator.Get(), "child %d", idx)
	}
}

// Test_ContextFiniMany_ZeroesFinalised verifies that every context
// finalised together is left zeroed, as ContextFini leaves one.
func Test_ContextFiniMany_ZeroesFinalised(t *testing.T) {
	tree := newContextTree(6, 0)
	children := tree.Children

	shmalloc.ContextFiniMany([]*layout.MemoryContext{&children[5], &children[0], &children[3], &children[2]})

	for _, idx := range []int{0, 2, 3, 5} {
		require.True(t, isZeroed(&children[idx]), "child %d", idx)
	}
}

// Test_ContextFiniMany_KeepsNestedParentsChildrenInOrder verifies that
// finalising a child of a kept nested parent beside a child of the root
// leaves the nested parent's other children in their order.
func Test_ContextFiniMany_KeepsNestedParentsChildrenInOrder(t *testing.T) {
	tree := newContextTree(3, 3)
	grandchildren := tree.Spare
	for idx := range 3 {
		shmalloc.ContextInitFrom(&grandchildren[idx], &tree.Children[2], fmt.Sprintf("g%d", idx))
	}

	shmalloc.ContextFiniMany([]*layout.MemoryContext{&grandchildren[1], &tree.Children[0]})

	require.Equal(t, []*layout.MemoryContext{&grandchildren[2], &grandchildren[0]}, childrenOf(&tree.Children[2]))
	require.Equal(t, []*layout.MemoryContext{&tree.Children[2], &tree.Children[1]}, childrenOf(tree.Root))
}

// Test_ContextFiniMany_DetachesTheirChildren verifies that the children of
// a finalised context are left without a parent or a sibling, and can be
// finalised after it, while those of a context kept stay linked.
func Test_ContextFiniMany_DetachesTheirChildren(t *testing.T) {
	tree := newContextTree(2, 3)
	grandchildren := tree.Spare
	shmalloc.ContextInitFrom(&grandchildren[0], &tree.Children[0], "a")
	shmalloc.ContextInitFrom(&grandchildren[1], &tree.Children[0], "b")
	shmalloc.ContextInitFrom(&grandchildren[2], &tree.Children[1], "kept")

	shmalloc.ContextFiniMany([]*layout.MemoryContext{&tree.Children[0]})

	for idx := range 2 {
		require.Nil(t, grandchildren[idx].Parent.Get(), "grandchild %d", idx)
		require.Nil(t, grandchildren[idx].NextSibling.Get(), "grandchild %d", idx)
		shmalloc.ContextFini(&grandchildren[idx])
		require.True(t, isZeroed(&grandchildren[idx]), "grandchild %d", idx)
	}
	require.Equal(t, []*layout.MemoryContext{&grandchildren[2]}, childrenOf(&tree.Children[1]))
}

// Test_ContextFiniMany_FinalisesParentsWithTheirChildren verifies that
// finalising a parent and one of its children together, in either order,
// beside a child of another parent, unlinks and zeroes all three and
// detaches the parent's other children.
func Test_ContextFiniMany_FinalisesParentsWithTheirChildren(t *testing.T) {
	cases := []struct {
		name       string
		childFirst bool
	}{
		{name: "child before its parent", childFirst: true},
		{name: "parent before its child", childFirst: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree := newContextTree(3, 3)
			grandchildren := tree.Spare
			for idx := range 3 {
				shmalloc.ContextInitFrom(&grandchildren[idx], &tree.Children[1], fmt.Sprintf("g%d", idx))
			}
			contexts := []*layout.MemoryContext{&grandchildren[1], &tree.Children[1]}
			if !tc.childFirst {
				slices.Reverse(contexts)
			}
			contexts = append(contexts, &tree.Children[0])

			shmalloc.ContextFiniMany(contexts)

			require.Equal(t, []*layout.MemoryContext{&tree.Children[2]}, childrenOf(tree.Root))
			for _, idx := range []int{0, 2} {
				require.Nil(t, grandchildren[idx].Parent.Get(), "grandchild %d", idx)
				require.Nil(t, grandchildren[idx].NextSibling.Get(), "grandchild %d", idx)
			}
			for _, context := range contexts {
				require.True(t, isZeroed(context), context)
			}
		})
	}
}

// Test_ContextFiniMany_FinalisesRoot verifies that a root finalised with
// one of its children is zeroed with it, and its other children are
// detached.
func Test_ContextFiniMany_FinalisesRoot(t *testing.T) {
	tree := newContextTree(3, 0)

	shmalloc.ContextFiniMany([]*layout.MemoryContext{tree.Root, &tree.Children[1]})

	require.True(t, isZeroed(tree.Root))
	require.True(t, isZeroed(&tree.Children[1]))
	for _, idx := range []int{0, 2} {
		require.Nil(t, tree.Children[idx].Parent.Get(), "child %d", idx)
		require.Nil(t, tree.Children[idx].NextSibling.Get(), "child %d", idx)
	}
}

// Test_ContextFiniMany_IgnoresEmptyBatch verifies that finalising no
// contexts leaves the tree as it is.
func Test_ContextFiniMany_IgnoresEmptyBatch(t *testing.T) {
	tree := newContextTree(3, 0)

	shmalloc.ContextFiniMany(nil)

	require.Equal(t, []*layout.MemoryContext{&tree.Children[2], &tree.Children[1], &tree.Children[0]}, childrenOf(tree.Root))
	require.Equal(t, tree.Allocator, tree.Root.BlockAllocator.Get())
}

// Test_ContextFiniMany_IgnoresFinalisedContext verifies that a context
// finalised before is left as it is, and the tree with it.
func Test_ContextFiniMany_IgnoresFinalisedContext(t *testing.T) {
	tree := newContextTree(3, 0)
	shmalloc.ContextFini(&tree.Children[0])

	shmalloc.ContextFiniMany([]*layout.MemoryContext{&tree.Children[0]})

	require.True(t, isZeroed(&tree.Children[0]))
	require.Equal(t, []*layout.MemoryContext{&tree.Children[2], &tree.Children[1]}, childrenOf(tree.Root))
}

// Test_ContextFiniMany_FinalisesRepeatedContextOnce verifies that a context
// named twice, beside one finalised before, is unlinked and zeroed once.
func Test_ContextFiniMany_FinalisesRepeatedContextOnce(t *testing.T) {
	tree := newContextTree(3, 0)
	shmalloc.ContextFini(&tree.Children[0])

	shmalloc.ContextFiniMany([]*layout.MemoryContext{&tree.Children[0], &tree.Children[1], &tree.Children[1]})

	require.Equal(t, []*layout.MemoryContext{&tree.Children[2]}, childrenOf(tree.Root))
	require.True(t, isZeroed(&tree.Children[1]))
}

// Test_ContextFiniMany_PanicsOnMixedAllocators verifies that contexts of
// two allocators panic before either is touched.
func Test_ContextFiniMany_PanicsOnMixedAllocators(t *testing.T) {
	first := newContextTree(1, 0)
	second := newContextTree(1, 0)

	require.Panics(t, func() {
		shmalloc.ContextFiniMany([]*layout.MemoryContext{&first.Children[0], &second.Children[0]})
	})

	require.Equal(t, []*layout.MemoryContext{&first.Children[0]}, childrenOf(first.Root))
	require.Equal(t, []*layout.MemoryContext{&second.Children[0]}, childrenOf(second.Root))
}

// Benchmark_ContextFiniMany_ReplacedChildren measures finalising the older
// half of a root's children, one by one and together, per context.
//
// The older half is made first, as the objects an update replaced are made
// before their replacements, so each one-by-one unlink walks past every
// newer child.
func Benchmark_ContextFiniMany_ReplacedChildren(b *testing.B) {
	modes := []struct {
		name string
		fini func(contexts []*layout.MemoryContext)
	}{
		{name: "one by one", fini: func(contexts []*layout.MemoryContext) {
			for _, context := range contexts {
				shmalloc.ContextFini(context)
			}
		}},
		{name: "together", fini: shmalloc.ContextFiniMany},
	}
	for _, mode := range modes {
		for _, count := range []int{1000, 8000} {
			b.Run(fmt.Sprintf("%s/replaced=%d", mode.name, count), func(b *testing.B) {
				replaced := make([]*layout.MemoryContext, count)
				rounds := 0
				for b.Loop() {
					b.StopTimer()
					tree := newContextTree(2*count, 0)
					for idx := range replaced {
						replaced[idx] = &tree.Children[idx]
					}
					b.StartTimer()
					mode.fini(replaced)
					rounds++
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(rounds*count), "ns/context")
			})
		}
	}
}

// contextChurn initialises transient under root and finalises it again,
// rounds times, allocating blocks of sizes through transient, persistent
// and root in turn while it lives, and fails when a block's mark was
// overwritten while it was held.
func contextChurn(root, persistent, transient *layout.MemoryContext, sizes []uintptr, rounds int, mark byte) error {
	owners := []*layout.MemoryContext{transient, persistent, root}
	blocks := make([][]byte, len(sizes))
	for range rounds {
		shmalloc.ContextInitFrom(transient, root, "transient")
		for idx, size := range sizes {
			address := shmalloc.ContextAlloc(owners[idx%3], size)
			if address == nil {
				return fmt.Errorf("no block of %d bytes", size)
			}
			blocks[idx] = unsafe.Slice((*byte)(address), size)
			for pos := range blocks[idx] {
				blocks[idx][pos] = mark
			}
		}
		for idx, block := range blocks {
			for pos, value := range block {
				if value != mark {
					return fmt.Errorf("block of %d bytes overwritten at %d", len(block), pos)
				}
			}
			shmalloc.ContextFree(owners[idx%3], unsafe.Pointer(&block[0]), sizes[idx])
		}
		shmalloc.ContextFini(transient)
	}
	return nil
}

// watchdog aborts the test binary when the test runs past limit.
//
// A context tree whose sibling links a race tangled into a cycle makes a
// teardown walk spin, which no test failure can stop.
func watchdog(t *testing.T, limit time.Duration) {
	t.Helper()
	timer := time.AfterFunc(limit, func() {
		panic(fmt.Sprintf("%s did not finish in %s", t.Name(), limit))
	})
	t.Cleanup(func() { timer.Stop() })
}

// requireBalanced fails when a context's frees do not match its
// allocations.
func requireBalanced(t *testing.T, context *layout.MemoryContext) {
	t.Helper()
	require.Equal(t, context.BallocCount, context.BfreeCount, "context %q", shm.String(context.Name[:]))
	require.Equal(t, context.BallocSize, context.BfreeSize, "context %q", shm.String(context.Name[:]))
}

// Test_Context_ConcurrentChurn verifies that goroutines allocating
// through sibling contexts of one root, and adding and removing siblings
// of their own, lose no block, no count and no sibling.
//
// Every worker keeps a persistent child for its whole run and adds and
// removes a transient one each round, allocating through all three; in
// the end only the persistent children remain under the root.
func Test_Context_ConcurrentChurn(t *testing.T) {
	// Few blocks and many rounds keep the splices of the tree frequent.
	const (
		workers = 8
		rounds  = 5000
		blocks  = 3
	)
	watchdog(t, time.Minute)
	memory, allocator := newAllocatorRegion(t)
	root := (*layout.MemoryContext)(memory.context(0))
	shmalloc.ContextInit(root, "root", allocator)
	persistent := func(worker int) *layout.MemoryContext {
		return (*layout.MemoryContext)(memory.context(1 + worker))
	}
	transient := func(worker int) *layout.MemoryContext {
		return (*layout.MemoryContext)(memory.context(1 + workers + worker))
	}
	for worker := range workers {
		shmalloc.ContextInitFrom(persistent(worker), root, fmt.Sprintf("worker %d", worker))
	}
	free := shmalloc.FreeSize(allocator)
	sizes := churnSizes()[:blocks]

	var group errgroup.Group
	for worker := range workers {
		group.Go(func() error {
			return contextChurn(root, persistent(worker), transient(worker), sizes, rounds, byte(1+worker))
		})
	}

	require.NoError(t, group.Wait())
	require.Equal(t, free, shmalloc.FreeSize(allocator))
	requireBalanced(t, root)
	var children []*layout.MemoryContext
	for child := root.FirstChild.Get(); child != nil && len(children) <= contextCount; child = child.NextSibling.Get() {
		require.Same(t, root, child.Parent.Get())
		requireBalanced(t, child)
		children = append(children, child)
	}
	var want []*layout.MemoryContext
	for worker := range workers {
		want = append(want, persistent(worker))
	}
	require.ElementsMatch(t, want, children)
}

// Test_ContextRealloc_MovesBlock verifies that a move keeps the bytes both
// sizes cover, counts an allocation of the new size and a free of the old
// one, if any, against the context, and that freeing the moved block
// returns every byte to the allocator.
func Test_ContextRealloc_MovesBlock(t *testing.T) {
	cases := []struct {
		name       string
		oldSize    uintptr
		newSize    uintptr
		allocCount uint64
		freeCount  uint64
	}{
		{name: "grow", oldSize: 64, newSize: 200, allocCount: 1, freeCount: 1},
		{name: "shrink", oldSize: 200, newSize: 64, allocCount: 1, freeCount: 1},
		{name: "from no block", oldSize: 0, newSize: 64, allocCount: 1, freeCount: 0},
		{name: "to zero size", oldSize: 64, newSize: 0, allocCount: 0, freeCount: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory, allocator := newAllocatorRegion(t)
			context := (*layout.MemoryContext)(memory.context(0))
			shmalloc.ContextInit(context, "realloc", allocator)
			free := shmalloc.FreeSize(allocator)
			var data unsafe.Pointer
			if tc.oldSize != 0 {
				data = shmalloc.ContextAlloc(context, tc.oldSize)
				require.NotNil(t, data)
				block := unsafe.Slice((*byte)(data), tc.oldSize)
				for idx := range block {
					block[idx] = byte(7 + idx)
				}
			}
			kept := min(tc.oldSize, tc.newSize)
			var want []byte
			if kept != 0 {
				want = bytes.Clone(unsafe.Slice((*byte)(data), kept))
			}
			allocCount, allocSize := context.BallocCount, context.BallocSize
			freeCount, freeSize := context.BfreeCount, context.BfreeSize

			moved := shmalloc.ContextRealloc(context, data, tc.oldSize, tc.newSize)

			require.Equal(t, tc.newSize == 0, moved == nil)
			if kept != 0 {
				require.Equal(t, want, unsafe.Slice((*byte)(moved), kept), "the kept bytes")
			}
			require.Equal(t, allocCount+tc.allocCount, context.BallocCount)
			require.Equal(t, allocSize+tc.allocCount*uint64(tc.newSize), context.BallocSize)
			require.Equal(t, freeCount+tc.freeCount, context.BfreeCount)
			require.Equal(t, freeSize+tc.freeCount*uint64(tc.oldSize), context.BfreeSize)

			shmalloc.ContextFree(context, moved, tc.newSize)
			require.Equal(t, free, shmalloc.FreeSize(allocator), "free bytes after the final free")
		})
	}
}

// Test_ContextRealloc_KeepsBlockWhenExhausted verifies that a move to a
// size no free block holds returns nil and leaves the old block
// allocated, its bytes and the context's counts as they were.
func Test_ContextRealloc_KeepsBlockWhenExhausted(t *testing.T) {
	memory, allocator := newAllocatorRegion(t)
	context := (*layout.MemoryContext)(memory.context(0))
	shmalloc.ContextInit(context, "exhausted", allocator)
	data := shmalloc.ContextAlloc(context, 64)
	require.NotNil(t, data)
	block := unsafe.Slice((*byte)(data), 64)
	for idx := range block {
		block[idx] = byte(7 + idx)
	}
	want := bytes.Clone(block)
	counts := bytes.Clone(bytesOf(context))
	free := shmalloc.FreeSize(allocator)

	require.Nil(t, shmalloc.ContextRealloc(context, data, 64, arenaSize+1))

	require.Equal(t, want, block)
	require.Equal(t, counts, bytesOf(context), "the context")
	require.Equal(t, free, shmalloc.FreeSize(allocator))
}

// expandCounts are the item counts the growable array cases grow to: none,
// one, both sides of the first doublings and past the fourth.
var expandCounts = []uint64{0, 1, 2, 3, 4, 5, 8, 9, 17}

// itemBytes views the bytes of an array's item idx.
func itemBytes[T any](array *T, idx uint64) []byte {
	item := unsafe.Add(unsafe.Pointer(array), uintptr(idx)*unsafe.Sizeof(*array))
	return unsafe.Slice((*byte)(item), unsafe.Sizeof(*array))
}

// growArray grows an array of T in the context one item at a time to the
// count, filling each new item with the byte one past its index, and
// returns the array.
func growArray[T any](t *testing.T, context *layout.MemoryContext, count uint64) (*T, uint64) {
	t.Helper()
	var array *T
	var grown uint64
	for grown < count {
		require.True(t, shmalloc.ExpandArray(context, &array, &grown), "growth to %d items", grown+1)
		item := itemBytes(array, grown-1)
		for idx := range item {
			item[idx] = byte(grown)
		}
	}
	return array, grown
}

// requireItems fails unless each of the array's items holds the byte one
// past its index.
func requireItems[T any](t *testing.T, array *T, count uint64) {
	t.Helper()
	for idx := range count {
		require.Equal(t, bytes.Repeat([]byte{byte(idx + 1)}, int(unsafe.Sizeof(*array))), itemBytes(array, idx), "item %d", idx)
	}
}

// expandArrayDoubles grows an array of T to 17 items and checks the blocks
// it moved through and its items.
func expandArrayDoubles[T any](t *testing.T) {
	memory, allocator := newAllocatorRegion(t)
	context := (*layout.MemoryContext)(memory.context(0))
	shmalloc.ContextInit(context, "array", allocator)
	itemSize := uint64(unsafe.Sizeof(*new(T)))

	var array *T
	var count uint64
	var blocks []uint64
	for count < 17 {
		allocated := context.BallocSize
		require.True(t, shmalloc.ExpandArray(context, &array, &count))
		item := itemBytes(array, count-1)
		for idx := range item {
			item[idx] = byte(count)
		}
		if moved := context.BallocSize - allocated; moved != 0 {
			blocks = append(blocks, moved/itemSize)
		}
	}

	require.Equal(t, []uint64{1, 2, 4, 8, 16, 32}, blocks, "the items of each block in turn")
	requireItems(t, array, count)
	require.Equal(t, 32*itemSize, context.BallocSize-context.BfreeSize, "the bytes the array holds")
}

// Test_ExpandArray_DoublesAtPowersOfTwo verifies that an array moves to a
// block of twice its items each time its count reaches a power of two,
// starting from one item, and keeps its items across the moves.
func Test_ExpandArray_DoublesAtPowersOfTwo(t *testing.T) {
	t.Run("12-byte items", expandArrayDoubles[[12]byte])
	t.Run("32-byte items", expandArrayDoubles[[32]byte])
}

// expandArrayRefused grows an array of T to each count, then grows it once
// more with no free block left.
func expandArrayRefused[T any](t *testing.T) {
	for _, count := range expandCounts {
		t.Run(fmt.Sprintf("%d items", count), func(t *testing.T) {
			memory, allocator := newAllocatorRegion(t)
			context := (*layout.MemoryContext)(memory.context(0))
			shmalloc.ContextInit(context, "array", allocator)
			array, grown := growArray[T](t, context, count)
			before := array
			counts := bytes.Clone(bytesOf(context))
			full := count&(count-1) == 0

			restore := nativetest.LeaveOnly(t, allocator)
			grew := shmalloc.ExpandArray(context, &array, &grown)
			restore()

			if full {
				require.False(t, grew, "a full array grows only into a new block")
				require.Equal(t, count, grown, "the count")
				require.Equal(t, counts, bytesOf(context), "the context")
			} else {
				require.True(t, grew, "an array with room grows in place")
				require.Equal(t, count+1, grown, "the count")
			}
			require.Same(t, before, array, "the array")
			requireItems(t, array, count)
		})
	}
}

// Test_ExpandArray_RefusedGrowthKeepsArray verifies that a full array no
// free block can take stays where it was, its count and items unchanged,
// while an array with room grows without a block.
func Test_ExpandArray_RefusedGrowthKeepsArray(t *testing.T) {
	t.Run("12-byte items", expandArrayRefused[[12]byte])
	t.Run("32-byte items", expandArrayRefused[[32]byte])
}

// freeExpArrayBalances grows an array of T to each count, then frees it.
func freeExpArrayBalances[T any](t *testing.T) {
	for _, count := range expandCounts {
		t.Run(fmt.Sprintf("%d items", count), func(t *testing.T) {
			memory, allocator := newAllocatorRegion(t)
			context := (*layout.MemoryContext)(memory.context(0))
			shmalloc.ContextInit(context, "array", allocator)
			free := shmalloc.FreeSize(allocator)
			array, grown := growArray[T](t, context, count)

			shmalloc.FreeExpArray(context, array, grown)

			require.Equal(t, free, shmalloc.FreeSize(allocator), "the allocator's free bytes")
			requireBalanced(t, context)
		})
	}
}

// Test_FreeExpArray_ReturnsEveryByte verifies that freeing an array at the
// capacity its count grew it to gives the allocator back every byte, and
// that an array of no items frees nothing.
func Test_FreeExpArray_ReturnsEveryByte(t *testing.T) {
	t.Run("12-byte items", freeExpArrayBalances[[12]byte])
	t.Run("32-byte items", freeExpArrayBalances[[32]byte])
}
