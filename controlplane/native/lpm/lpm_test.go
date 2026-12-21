//go:build linux && (amd64 || arm64)

package lpm_test

import (
	"bytes"
	"fmt"
	"net/netip"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"pgregory.net/rapid"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// keyRange is an insert of the keys from the start through the end, both
// included, mapped to the value.
type keyRange struct {
	From  []byte
	To    []byte
	Value uint32
}

// prefixRange returns the insert of every address of a prefix.
func prefixRange(prefix string, value uint32) keyRange {
	network := xnetip.MustParseNetwork(prefix)
	return keyRange{From: network.Addr().AsSlice(), To: network.LastAddr().AsSlice(), Value: value}
}

// spreadRanges returns count /25 ranges over distinct second octets, each
// splitting two pages off the tree, so 40 of them span more than one chunk
// of the builder's pages.
func spreadRanges(count int) []keyRange {
	ranges := make([]keyRange, 0, count)
	for idx := range count {
		ranges = append(ranges, prefixRange(fmt.Sprintf("10.%d.%d.128/25", idx, idx%7), uint32(idx)))
	}
	return ranges
}

// treeMemory is what the memory of a test's tree holds before its arena.
// Its entity has no agent, so it keeps a tree's slice in one block.
type treeMemory struct {
	Allocator layout.BlockAllocator
	Entity    layout.CpEntity
	Tree      layout.Lpm
}

// newTreeMemory returns an allocator over a 1 MiB arena, an entity whose
// root memory context allocates from it and room for a tree, all in one
// block of Go memory that the relative pointers stay within.
func newTreeMemory() *treeMemory {
	backing := make([]byte, 1<<20)
	memory := (*treeMemory)(unsafe.Pointer(&backing[0]))
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Allocator)
	shmalloc.PutArena(&memory.Allocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Entity.MemoryContext, "owner", &memory.Allocator)
	return memory
}

// mappedTreeMemory is what the memory of a test's tree holds before its
// arena when its entity's agent serves a dataplane that maps slices.
type mappedTreeMemory struct {
	Dp     layout.DpConfig
	Cp     layout.CpConfig
	Agent  layout.Agent
	Entity layout.CpEntity
	Tree   layout.Lpm
}

// newMappedTreeMemory returns an agent over a 1 MiB arena whose dataplane
// maps slices at the page size, an entity of the agent and room for a
// tree, all in one block of Go memory that the relative pointers stay
// within.
func newMappedTreeMemory(pageSize uint64) *mappedTreeMemory {
	backing := make([]byte, 1<<20)
	memory := (*mappedTreeMemory)(unsafe.Pointer(&backing[0]))
	arena := unsafe.Sizeof(*memory)
	memory.Dp.VmapPageSize = pageSize
	memory.Agent.DpConfig.Set(&memory.Dp)
	memory.Agent.CpConfig.Set(&memory.Cp)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "agent", &memory.Agent.BlockAllocator)
	memory.Entity.Agent.Set(&memory.Agent)
	shmalloc.ContextInitFrom(&memory.Entity.MemoryContext, &memory.Agent.MemoryContext, "owner")
	return memory
}

// newBuilder returns the builder of a tree of the inserts, in their order.
func newBuilder(t require.TestingT, ranges []keyRange) *lpm.Builder {
	builder := lpm.NewBuilder()
	for _, insert := range ranges {
		require.NoError(t, builder.Insert(insert.From, insert.To, insert.Value))
	}
	return builder
}

// buildTree returns a tree of the inserts, in their order, built into
// the memory of a test without an owning entity, so in one block.
func buildTree(t require.TestingT, ranges []keyRange) *layout.Lpm {
	memory := newTreeMemory()
	require.NoError(t, newBuilder(t, ranges).Build(&memory.Tree, &memory.Entity, "tree"))
	return &memory.Tree
}

// requireZeroed asserts that every byte of a tree is zero.
func requireZeroed(t *testing.T, tree *layout.Lpm) {
	t.Helper()
	size := unsafe.Sizeof(*tree)
	require.Equal(t, make([]byte, size), unsafe.Slice((*byte)(unsafe.Pointer(tree)), size), "the tree's bytes")
}

// requireEmpty asserts that a builder maps no key: its tree walks as one
// unmapped stretch.
func requireEmpty(t *testing.T, builder *lpm.Builder, keySize int) {
	t.Helper()
	memory := newTreeMemory()
	require.NoError(t, builder.Build(&memory.Tree, &memory.Entity, "tree"))
	require.Equal(t, []stretch{{
		From:  make([]byte, keySize),
		To:    bytes.Repeat([]byte{0xff}, keySize),
		Value: lpm.InvalidValue,
	}}, walk(&memory.Tree, keySize))
}

// Test_Insert_RefusesKeySizes verifies that keys of no or differing sizes,
// or longer than 16 bytes, are refused before the tree is touched.
func Test_Insert_RefusesKeySizes(t *testing.T) {
	cases := []struct {
		name string
		from []byte
		to   []byte
	}{
		{name: "empty keys", from: []byte{}, to: []byte{}},
		{name: "keys of differing sizes", from: []byte{10, 0, 0, 0}, to: []byte{10, 0}},
		{name: "keys longer than 16 bytes", from: make([]byte, 17), to: make([]byte, 17)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := lpm.NewBuilder()
			require.Error(t, builder.Insert(tc.from, tc.to, 1))
			requireEmpty(t, builder, 1)
		})
	}
}

// Test_InsertInto_RefusesKeysOfAnotherSize verifies that keys of another
// size than the first insert's are refused before any tree of the builder
// is touched.
//
// A shorter key sharing its first byte with a longer one would reach the
// child page the longer key split, past its own last byte.
func Test_InsertInto_RefusesKeysOfAnotherSize(t *testing.T) {
	first := keyRange{From: []byte{10, 0}, To: []byte{10, 127}, Value: 1}
	want := walk(buildTree(t, []keyRange{first}), 2)
	cases := []struct {
		name string
		// further adds a root for the refused insert.
		further bool
		from    []byte
		to      []byte
	}{
		{name: "shorter key sharing the first byte", from: []byte{10}, to: []byte{10}},
		{name: "longer key", from: []byte{10, 0, 0}, to: []byte{10, 255, 255}},
		{name: "key of another size in a further tree", further: true, from: []byte{10}, to: []byte{11}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := newBuilder(t, []keyRange{first})
			root := uint32(0)
			if tc.further {
				var err error
				root, err = builder.NewRoot()
				require.NoError(t, err)
			}

			err := builder.InsertInto(root, tc.from, tc.to, 2)
			require.ErrorContains(t, err, fmt.Sprintf("are 2 bytes, not %d", len(tc.from)))

			memory := newTreeMemory()
			require.NoError(t, builder.Build(&memory.Tree, &memory.Entity, "tree"))
			require.Equal(t, want, walk(&memory.Tree, 2))
			if tc.further {
				require.Equal(t, lpm.InvalidValue, lookupFrom(&memory.Tree, root, []byte{10, 0}), "the further tree's first key")
				require.Equal(t, lpm.InvalidValue, lookupFrom(&memory.Tree, root, []byte{11, 255}), "the further tree's last key")
			}
		})
	}
}

// Test_Insert_RefusesValues verifies that a value a slot cannot keep, the
// invalid value and above, is refused by name before the tree is touched.
func Test_Insert_RefusesValues(t *testing.T) {
	cases := []struct {
		name  string
		value uint32
	}{
		{name: "invalid value", value: lpm.InvalidValue},
		{name: "largest value", value: ^uint32(0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := lpm.NewBuilder()
			err := builder.Insert([]byte{10, 0, 0, 0}, []byte{10, 255, 255, 255}, tc.value)
			require.ErrorContains(t, err, fmt.Sprintf("%#x", tc.value))
			requireEmpty(t, builder, 4)
		})
	}
}

// Test_InsertPrefix_MapsNetwork verifies that a prefix maps its network's
// first through last address, host bits cleared, and nothing around it.
func Test_InsertPrefix_MapsNetwork(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
		before []byte
		first  []byte
		last   []byte
		after  []byte
	}{
		{
			name:   "ipv4 prefix with host bits",
			prefix: "10.1.2.77/24",
			before: []byte{10, 1, 1, 255},
			first:  []byte{10, 1, 2, 0},
			last:   []byte{10, 1, 2, 255},
			after:  []byte{10, 1, 3, 0},
		},
		{
			name:   "ipv6 prefix",
			prefix: "2001:db8::1/127",
			before: netip.MustParseAddr("2001:db7:ffff:ffff:ffff:ffff:ffff:ffff").AsSlice(),
			first:  netip.MustParseAddr("2001:db8::").AsSlice(),
			last:   netip.MustParseAddr("2001:db8::1").AsSlice(),
			after:  netip.MustParseAddr("2001:db8::2").AsSlice(),
		},
		{
			name:   "ipv4-mapped prefix in an ipv6 tree",
			prefix: "::ffff:10.1.2.0/120",
			before: netip.MustParseAddr("::ffff:10.1.1.255").AsSlice(),
			first:  netip.MustParseAddr("::ffff:10.1.2.0").AsSlice(),
			last:   netip.MustParseAddr("::ffff:10.1.2.255").AsSlice(),
			after:  netip.MustParseAddr("::ffff:10.1.3.0").AsSlice(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := lpm.NewBuilder()
			require.NoError(t, builder.InsertPrefix(netip.MustParsePrefix(tc.prefix), 7))
			memory := newTreeMemory()
			require.NoError(t, builder.Build(&memory.Tree, &memory.Entity, "tree"))
			t.Cleanup(func() { lpm.Free(&memory.Tree, &memory.Entity) })

			require.Equal(t, lpm.InvalidValue, lookup(&memory.Tree, tc.before), "the address before the network")
			require.Equal(t, uint32(7), lookup(&memory.Tree, tc.first), "the network's first address")
			require.Equal(t, uint32(7), lookup(&memory.Tree, tc.last), "the network's last address")
			require.Equal(t, lpm.InvalidValue, lookup(&memory.Tree, tc.after), "the address after the network")
		})
	}
}

// Test_InsertPrefix_RefusesInvalidPrefix verifies that an invalid prefix
// is refused before the tree is touched.
func Test_InsertPrefix_RefusesInvalidPrefix(t *testing.T) {
	cases := []struct {
		name   string
		prefix netip.Prefix
	}{
		{name: "zero prefix"},
		{name: "prefix longer than its address", prefix: netip.PrefixFrom(netip.MustParseAddr("10.0.0.0"), 33)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := lpm.NewBuilder()
			require.Error(t, builder.InsertPrefix(tc.prefix, 1))
			requireEmpty(t, builder, 4)
		})
	}
}

// Test_Build_ExhaustionLeavesZeroedTree verifies that a build whose
// memory runs out for the pages or for their extent table fails as
// exhausted, gives the allocator back every byte and leaves the tree
// zeroed, its memory context unlinked.
func Test_Build_ExhaustionLeavesZeroedTree(t *testing.T) {
	ranges := []keyRange{prefixRange("10.1.0.0/16", 1), prefixRange("10.2.3.0/24", 2)}
	builder := newBuilder(t, ranges)
	pages := uintptr(buildTree(t, ranges).Pages.ElemLen) * unsafe.Sizeof(layout.LpmPage{})
	cases := []struct {
		name string
		// kept are the requests the allocator's free blocks serve.
		kept []uintptr
	}{
		{name: "no room for the pages"},
		{name: "no room for the extent table", kept: []uintptr{pages}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newTreeMemory()
			nativetest.LeaveOnly(t, &memory.Allocator, tc.kept...)
			free := shmalloc.FreeSize(&memory.Allocator)

			err := builder.Build(&memory.Tree, &memory.Entity, "tree")
			require.ErrorIs(t, err, shmalloc.ErrNoMemory)

			require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator), "the allocator's free bytes")
			requireZeroed(t, &memory.Tree)
			require.True(t, memory.Entity.MemoryContext.FirstChild.IsNil(), "the tree's memory context is unlinked")
		})
	}
}

// Test_Build_RefusesTreePastOneBlockOnGigabytePages verifies that a tree
// of more pages than the largest block holds is refused as an invalid
// argument when its dataplane maps slices at 1 GiB, where a slice cannot
// split, and that the refusal takes no byte and leaves the tree zeroed.
//
// On 2 MiB pages the same tree splits, so its build runs out of the test's
// arena instead.
func Test_Build_RefusesTreePastOneBlockOnGigabytePages(t *testing.T) {
	builder := lpm.NewBuilder()
	// Page 0 and these roots take one page past the largest block.
	for range shmalloc.MaxSize / unsafe.Sizeof(layout.LpmPage{}) {
		_, err := builder.NewRoot()
		require.NoError(t, err)
	}
	cases := []struct {
		name     string
		pageSize uint64
		want     error
	}{
		{name: "1 GiB pages", pageSize: 1 << 30, want: sdk.ErrInvalidArgument},
		{name: "2 MiB pages", pageSize: 2 << 20, want: shmalloc.ErrNoMemory},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newMappedTreeMemory(tc.pageSize)
			free := shmalloc.FreeSize(&memory.Agent.BlockAllocator)

			err := builder.Build(&memory.Tree, &memory.Entity, "tree")

			require.ErrorIs(t, err, tc.want)
			require.Equal(t, free, shmalloc.FreeSize(&memory.Agent.BlockAllocator), "the allocator's free bytes")
			requireZeroed(t, &memory.Tree)
			require.True(t, memory.Entity.MemoryContext.FirstChild.IsNil(), "the tree's memory context is unlinked")
		})
	}
}

// Test_Free_ReturnsEveryByte verifies that freeing a built tree gives the
// allocator back every byte the build took and leaves the tree zeroed,
// its memory context unlinked.
func Test_Free_ReturnsEveryByte(t *testing.T) {
	memory := newTreeMemory()
	free := shmalloc.FreeSize(&memory.Allocator)
	builder := newBuilder(t, []keyRange{prefixRange("10.1.0.0/16", 1), prefixRange("2.3.4.0/24", 2)})
	require.NoError(t, builder.Build(&memory.Tree, &memory.Entity, "tree"))

	lpm.Free(&memory.Tree, &memory.Entity)

	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator), "the allocator's free bytes")
	requireZeroed(t, &memory.Tree)
	require.True(t, memory.Entity.MemoryContext.FirstChild.IsNil(), "the tree's memory context is unlinked")
}

// referenceValue returns the value of the last insert covering a key, or
// C's invalid value if none does.
func referenceValue(ranges []keyRange, key []byte) uint32 {
	value := lpm.InvalidValue
	for _, insert := range ranges {
		if bytes.Compare(insert.From, key) <= 0 && bytes.Compare(key, insert.To) <= 0 {
			value = insert.Value
		}
	}
	return value
}

// Test_Insert_MatchesReference verifies that a tree maps every key to the
// value of the last insert covering it, and keys no insert covers to C's
// invalid value.
func Test_Insert_MatchesReference(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		keySize, ranges := drawTree(t)
		requireWalkMatches(t, ranges, keySize, func(_ *layout.Lpm, key []byte) uint32 {
			return referenceValue(ranges, key)
		})
	})
}

// Test_InsertInto_KeepsTreesApart verifies that the roots of one builder,
// their inserts interleaved and their ranges overlapping, each map every
// key to the value of the last insert of its own tree covering it.
//
// Each further root comes after the trees before it took child pages, as
// each tree's first insert is one key, so a root's page differs from its
// ordinal. A tree's value changes only at a range's start and past its
// end, so checking every tree at the zero key and at those keys of all
// trees covers every key and finds any value one tree takes from another.
func Test_InsertInto_KeepsTreesApart(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		keySize := rapid.SampledFrom([]int{2, 4, 16}).Draw(t, "key size")
		// More than two trees of 16-byte keys outgrow the test's memory.
		most := 4
		if keySize == 16 {
			most = 2
		}
		trees := make([][]keyRange, rapid.IntRange(2, most).Draw(t, "trees"))
		for tree := range trees {
			label := fmt.Sprintf("tree %d ", tree)
			key := rapid.SliceOfN(rapid.Byte(), keySize, keySize).Draw(t, label+"first key")
			first := keyRange{From: key, To: key, Value: rapid.Uint32Max(lpm.InvalidValue-1).Draw(t, label+"first value")}
			trees[tree] = append([]keyRange{first}, drawRanges(t, keySize, label)...)
		}
		builder := lpm.NewBuilder()
		roots := []uint32{0}
		// Round r inserts the (r - n)th range of the tree of root n, and
		// a further root follows each round until every tree has one.
		for round := 0; ; round++ {
			inserted := false
			for tree, root := range roots {
				if at := round - tree; at < len(trees[tree]) {
					insert := trees[tree][at]
					require.NoError(t, builder.InsertInto(root, insert.From, insert.To, insert.Value))
					inserted = true
				}
			}
			if len(roots) < len(trees) {
				root, err := builder.NewRoot()
				require.NoError(t, err)
				require.Greater(t, root, uint32(len(roots)), "the page of root %d after the child pages of the trees before it", len(roots))
				roots = append(roots, root)
				continue
			}
			if !inserted {
				break
			}
		}
		memory := newTreeMemory()
		require.NoError(t, builder.Build(&memory.Tree, &memory.Entity, "forest"))
		t.Cleanup(func() { lpm.Free(&memory.Tree, &memory.Entity) })

		keys := [][]byte{make([]byte, keySize)}
		for _, ranges := range trees {
			for _, insert := range ranges {
				keys = append(keys, insert.From)
				if past, ok := nextKey(insert.To); ok {
					keys = append(keys, past)
				}
			}
		}
		for tree, root := range roots {
			for _, key := range keys {
				require.Equal(t, referenceValue(trees[tree], key), lookupFrom(&memory.Tree, root, key), "the value of key %x from root %d", key, root)
			}
		}
	})
}

// Test_InsertInto_RefusesPagesThatAreNotRoots verifies that an insert into
// a child page or a page past the pages is refused by name before the tree
// is touched.
func Test_InsertInto_RefusesPagesThatAreNotRoots(t *testing.T) {
	ranges := []keyRange{prefixRange("10.1.2.0/24", 1)}
	want := walk(buildTree(t, ranges), 4)
	cases := []struct {
		name string
		root uint32
	}{
		{name: "child page", root: 1},
		{name: "page past the pages", root: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := newBuilder(t, ranges)
			err := builder.InsertInto(tc.root, []byte{10, 0, 0, 0}, []byte{10, 255, 255, 255}, 2)
			require.ErrorContains(t, err, fmt.Sprintf("page %d", tc.root))

			memory := newTreeMemory()
			require.NoError(t, builder.Build(&memory.Tree, &memory.Entity, "tree"))
			require.Equal(t, want, walk(&memory.Tree, 4))
			require.Equal(t, uint64(3), memory.Tree.Pages.ElemLen, "the pages of the tree")
		})
	}
}
