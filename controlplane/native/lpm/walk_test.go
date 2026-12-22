//go:build linux && (amd64 || arm64)

package lpm_test

import (
	"bytes"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
)

// stretch is a run of keys a walk visited with one value, its keys
// copied out of the walk.
type stretch struct {
	From  []byte
	To    []byte
	Value uint32
}

// lookup returns the value the tree of root page 0 maps a key to, as
// lookupFrom reads it.
func lookup(tree *layout.Lpm, key []byte) uint32 {
	return lookupFrom(tree, 0, key)
}

// lookupFrom returns the value the tree of a root maps a key to, read as
// the dataplane's lookup reads it: from the root down the pages, a key
// byte each, to the first slot holding a value, each child at its index
// from the first page.
//
// The list of a test's entity names no page size, so the tree's pages lie in
// one block.
func lookupFrom(tree *layout.Lpm, root uint32, key []byte) uint32 {
	base := unsafe.Pointer(tree.Pages.Extents.Get().Block.Get())
	current := (*layout.LpmPage)(unsafe.Add(base, uintptr(root)*unsafe.Sizeof(layout.LpmPage{})))
	var slot uint32
	for _, keyByte := range key {
		slot = current.Values[keyByte]
		if slot&1 != 0 {
			break
		}
		current = (*layout.LpmPage)(unsafe.Add(base, uintptr(slot)*unsafe.Sizeof(layout.LpmPage{})/2))
	}
	return slot >> 1
}

// walk returns the stretches a walk of a tree visits, their keys copied
// out of the walk.
func walk(tree *layout.Lpm, keySize int) []stretch {
	var stretches []stretch
	lpm.Walk(tree, keySize, func(from, to []byte, value uint32) {
		stretches = append(stretches, stretch{From: bytes.Clone(from), To: bytes.Clone(to), Value: value})
	})
	return stretches
}

// nextKey returns the key after the given one, or false past the last
// key.
func nextKey(key []byte) ([]byte, bool) {
	next := bytes.Clone(key)
	for idx := len(next) - 1; idx >= 0; idx-- {
		next[idx]++
		if next[idx] != 0 {
			return next, true
		}
	}
	return next, false
}

// drawTree draws a key size and the inserts of a tree over keys of that
// size.
//
// Three in four key bytes are page edges or their neighbours, so the
// ranges nest, overlap and meet. At least half the values reach the top
// bit of the 31 a slot keeps. An insert of the whole key space may come
// first, and one in eight inserts swaps its ends, so it starts past its
// end unless both are one key.
func drawTree(t *rapid.T) (int, []keyRange) {
	keySize := rapid.SampledFrom([]int{1, 2, 3, 4, 8, 16}).Draw(t, "key size")
	return keySize, drawRanges(t, keySize, "")
}

// drawRanges draws the inserts of a tree over keys of the size, as
// drawTree does, their labels prefixed with the tree's.
func drawRanges(t *rapid.T, keySize int, tree string) []keyRange {
	edge := rapid.SampledFrom([]byte{0x00, 0x01, 0x7f, 0x80, 0xfe, 0xff})
	key := rapid.SliceOfN(rapid.OneOf(edge, edge, edge, rapid.Byte()), keySize, keySize)
	value := rapid.OneOf(rapid.Uint32Max(lpm.InvalidValue-1), rapid.Uint32Range(1<<30, lpm.InvalidValue-1))
	insert := rapid.Custom(func(t *rapid.T) keyRange {
		from, to := key.Draw(t, "from"), key.Draw(t, "to")
		if bytes.Compare(from, to) > 0 {
			from, to = to, from
		}
		if rapid.IntRange(0, 7).Draw(t, "reversed") == 7 {
			from, to = to, from
		}
		return keyRange{From: from, To: to, Value: value.Draw(t, "value")}
	})

	var ranges []keyRange
	if rapid.Bool().Draw(t, tree+"whole key space first") {
		whole := keyRange{From: make([]byte, keySize), To: bytes.Repeat([]byte{0xff}, keySize)}
		whole.Value = value.Draw(t, tree+"whole key space value")
		ranges = append(ranges, whole)
	}
	return append(ranges, rapid.SliceOfN(insert, 1, 6).Draw(t, tree+"inserts")...)
}

// requireWalkMatches asserts that the walk of a tree built from the
// ranges visits every key once, in ascending order, with the value the
// given reader finds for it in the tree.
//
// The stretches must tile the key space from the zero key through the
// last key. The value changes only at a range's start and past its end,
// so checking it there and at each stretch's start against the stretch
// holding the key covers every key.
func requireWalkMatches(t interface {
	require.TestingT
	Helper()
}, ranges []keyRange, keySize int, valueOf func(tree *layout.Lpm, key []byte) uint32) {
	t.Helper()
	tree := buildTree(t, ranges)
	stretches := walk(tree, keySize)

	next, more := make([]byte, keySize), true
	for _, visited := range stretches {
		require.True(t, more, "a stretch past the last key")
		require.Equal(t, next, visited.From, "a stretch starts right after the one before")
		require.LessOrEqual(t, bytes.Compare(visited.From, visited.To), 0, "a stretch ends before its start")
		next, more = nextKey(visited.To)
	}
	require.False(t, more, "the last stretch ends at the last key")

	keys := make([][]byte, 0, len(stretches)+2*len(ranges))
	for _, visited := range stretches {
		keys = append(keys, visited.From)
	}
	for _, insert := range ranges {
		keys = append(keys, insert.From)
		if past, ok := nextKey(insert.To); ok {
			keys = append(keys, past)
		}
	}
	for _, key := range keys {
		idx, _ := slices.BinarySearchFunc(stretches, key, func(visited stretch, key []byte) int {
			return bytes.Compare(visited.To, key)
		})
		require.Equal(t, valueOf(tree, key), stretches[idx].Value, "the value of key %x", key)
	}
}

// Test_Walk_Trees verifies that walking an empty tree, nested IPv4 and
// IPv6 prefixes and a tree of more than one chunk of the builder's pages
// visits every key once, in order, with its lookup value.
func Test_Walk_Trees(t *testing.T) {
	cases := []struct {
		name    string
		ranges  []keyRange
		keySize int
	}{
		{name: "no ranges", keySize: 4},
		{name: "nested ipv4 prefixes", keySize: 4, ranges: []keyRange{
			prefixRange("10.0.0.0/8", 1),
			prefixRange("10.1.2.128/25", 2),
			prefixRange("0.0.0.0/0", 3),
			prefixRange("10.1.0.0/16", 4),
		}},
		{name: "ipv6 prefixes", keySize: 16, ranges: []keyRange{
			prefixRange("2001:db8::/32", 1),
			prefixRange("2001:db8:1::/48", 2),
			prefixRange("::1/128", 3),
			prefixRange("fe80::/10", 4),
		}},
		{name: "pages past a builder chunk", keySize: 4, ranges: spreadRanges(40)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireWalkMatches(t, tc.ranges, tc.keySize, lookup)
		})
	}
}

// Test_Walk_ZeroedTreeMapsNothing verifies that a tree no build wrote
// walks as one stretch of unmapped keys.
func Test_Walk_ZeroedTreeMapsNothing(t *testing.T) {
	require.Equal(t, []stretch{{
		From:  make([]byte, 16),
		To:    bytes.Repeat([]byte{0xff}, 16),
		Value: lpm.InvalidValue,
	}}, walk(&layout.Lpm{}, 16))
}

// Test_Walk_RandomTrees verifies that walking random trees of keys from 1
// to 16 bytes visits every key once, in order, with its lookup value.
func Test_Walk_RandomTrees(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		keySize, ranges := drawTree(t)
		requireWalkMatches(t, ranges, keySize, lookup)
	})
}

// collectRanges returns the runs Ranges visits, their keys copied out.
func collectRanges(tree *layout.Lpm, keySize int) []keyRange {
	var runs []keyRange
	lpm.Ranges(tree, keySize, func(from, to []byte, value uint32) {
		runs = append(runs, keyRange{From: bytes.Clone(from), To: bytes.Clone(to), Value: value})
	})
	return runs
}

// Test_Ranges_Trees verifies that the runs of a tree merge equal values
// across page boundaries and split at unmapped gaps and at nested inserts
// of another value.
func Test_Ranges_Trees(t *testing.T) {
	cases := []struct {
		name    string
		keySize int
		ranges  []keyRange
		want    []keyRange
	}{
		{name: "no ranges", keySize: 4},
		{
			name:    "one insert across a page boundary",
			keySize: 2,
			ranges:  []keyRange{{From: []byte{0x00, 0xff}, To: []byte{0x01, 0x00}, Value: 1}},
			want:    []keyRange{{From: []byte{0x00, 0xff}, To: []byte{0x01, 0x00}, Value: 1}},
		},
		{
			name:    "neighbouring inserts of one value on two pages",
			keySize: 4,
			ranges:  []keyRange{prefixRange("10.0.0.128/25", 1), prefixRange("10.0.1.0/25", 1)},
			want:    []keyRange{{From: []byte{10, 0, 0, 128}, To: []byte{10, 0, 1, 127}, Value: 1}},
		},
		{
			name:    "unmapped gap between inserts of one value",
			keySize: 4,
			ranges:  []keyRange{prefixRange("10.0.0.0/24", 1), prefixRange("10.0.2.0/24", 1)},
			want:    []keyRange{prefixRange("10.0.0.0/24", 1), prefixRange("10.0.2.0/24", 1)},
		},
		{
			name:    "nested insert of another value",
			keySize: 4,
			ranges:  []keyRange{prefixRange("10.0.0.0/8", 1), prefixRange("10.1.0.0/16", 2)},
			want: []keyRange{
				{From: []byte{10, 0, 0, 0}, To: []byte{10, 0, 255, 255}, Value: 1},
				prefixRange("10.1.0.0/16", 2),
				{From: []byte{10, 2, 0, 0}, To: []byte{10, 255, 255, 255}, Value: 1},
			},
		},
		{
			name:    "whole ipv6 key space",
			keySize: 16,
			ranges:  []keyRange{prefixRange("::/0", 7)},
			want:    []keyRange{prefixRange("::/0", 7)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, collectRanges(buildTree(t, tc.ranges), tc.keySize))
		})
	}
}

// Test_Ranges_RandomTrees verifies that the runs of random trees cover
// exactly the mapped keys, each with its lookup value, in ascending order,
// and that no two neighbouring runs share a value.
//
// A run's value must hold at its ends and at every insert's start and
// past its end that falls in it; those same keys, the key past each run
// and the zero key outside every run must be unmapped. The value changes
// only at those keys, so they cover every key.
func Test_Ranges_RandomTrees(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		keySize, ranges := drawTree(t)
		tree := buildTree(t, ranges)
		runs := collectRanges(tree, keySize)

		keys := [][]byte{make([]byte, keySize)}
		for idx, run := range runs {
			require.NotEqual(t, lpm.InvalidValue, run.Value, "a run of unmapped keys")
			require.LessOrEqual(t, bytes.Compare(run.From, run.To), 0, "a run ends before its start")
			keys = append(keys, run.From, run.To)
			if past, ok := nextKey(run.To); ok {
				keys = append(keys, past)
			}
			if idx == 0 {
				continue
			}
			previous := runs[idx-1]
			require.Negative(t, bytes.Compare(previous.To, run.From), "runs ascend without overlap")
			if next, _ := nextKey(previous.To); bytes.Equal(next, run.From) {
				require.NotEqual(t, previous.Value, run.Value, "neighbouring runs of one value at %x", run.From)
			}
		}
		for _, insert := range ranges {
			keys = append(keys, insert.From)
			if past, ok := nextKey(insert.To); ok {
				keys = append(keys, past)
			}
		}
		for _, key := range keys {
			want := lpm.InvalidValue
			idx, _ := slices.BinarySearchFunc(runs, key, func(run keyRange, key []byte) int {
				return bytes.Compare(run.To, key)
			})
			if idx < len(runs) && bytes.Compare(runs[idx].From, key) <= 0 {
				want = runs[idx].Value
			}
			require.Equal(t, lookup(tree, key), want, "the value of key %x", key)
		}
	})
}
