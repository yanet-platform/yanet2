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

// Test_Insert_MatchesReference verifies that a tree maps every key to the
// value of the last insert covering it, and keys no insert covers to C's
// invalid value.
func Test_Insert_MatchesReference(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		keySize, ranges := drawTree(t)
		requireWalkMatches(t, ranges, keySize, func(_ *layout.Lpm, key []byte) uint32 {
			value := lpm.InvalidValue
			for _, insert := range ranges {
				if bytes.Compare(insert.From, key) <= 0 && bytes.Compare(key, insert.To) <= 0 {
					value = insert.Value
				}
			}
			return value
		})
	})
}
