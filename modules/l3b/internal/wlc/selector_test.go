package wlc_test

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/wlc"
)

func Test_Build_Reference(t *testing.T) {
	checksum := func(words []uint32) string {
		data := make([]byte, 0, len(words)*4)
		for _, word := range words {
			data = binary.BigEndian.AppendUint32(data, word)
		}
		return fmt.Sprintf("%x", sha256.Sum256(data))
	}
	keys := []string{"\x04\xc0\x00\x02\x01\x01\x00\x50\x00\x02i1", "\x04\xc0\x00\x02\x02\x01\x00\x50\x00\x02i1"}
	const mixed = "175902b0469e93db07c4b740ddc8ae3f2ed56bc4fbb42eb0f49d32d891d6e61d"
	var previous *wlc.Selector
	for _, tc := range []struct {
		weights, counts []uint32
		digest          string
	}{
		{[]uint32{1, 2}, []uint32{1056, 2144}, mixed},
		{[]uint32{1, 2}, []uint32{1056, 2144}, mixed},
		{[]uint32{0, 2}, []uint32{0, 3200}, "526af2849bb38bbe8df3f99db88f0380713f8596133fdcd119b9b01ee9fdc4f3"},
		{[]uint32{0, 0}, []uint32{0, 0}, "251941c68a174d6106ddc3799a65356749e7aea97645c2788b7dadff643c4f71"},
		{[]uint32{1, 0}, []uint32{3200, 0}, "59ec91dcb7dc65b5f928091cb0e25c26729a0a4453ebe7d8244fc1ceae7d9712"},
		{[]uint32{1, 2}, []uint32{1056, 2144}, mixed},
	} {
		next, ring, err := wlc.Build(previous, keys, tc.weights)
		require.NoError(t, err)
		state := next.Snapshot()
		require.Equal(t, "1ab7051b9d429e6ca0ceaf3a650e808cdddb3356071c043ebd5bc682c1968da0", checksum(state.Heads[0]))
		require.Equal(t, "49bf4e7965d29ef430d8491699504ed6ddafa6a6da697ee43645878003287446", checksum(state.Heads[1]))
		require.Equal(t, tc.digest, checksum(state.Lookup))
		require.Equal(t, tc.counts, state.Counts)
		require.EqualValues(t, len(state.Lookup)-len(ring), state.InvalidCells)
		require.Len(t, ring, int(tc.counts[0]+tc.counts[1]))
		previous = next
	}
	adjusted, _, err := wlc.Build(nil, keys, []uint32{1, 3})
	require.NoError(t, err)
	initialState := adjusted.Snapshot()
	require.Equal(t, []uint32{16, 48}, initialState.Requested)
	require.Equal(t, []uint32{14, 48}, initialState.Enabled)
	require.Equal(t, []uint32{864, 2336}, initialState.Counts)
	_, _, err = wlc.Build(adjusted, keys, []uint32{0, 0})
	require.NoError(t, err)
	storage := make([]uint32, len(initialState.Lookup))
	_, _, err = wlc.BuildInto(adjusted, keys, []uint32{3, 1}, storage[:len(storage)-1])
	require.Error(t, err)
	reordered, ring, err := wlc.BuildInto(adjusted, []string{keys[1], keys[0]}, []uint32{3, 1}, storage)
	require.NoError(t, err)
	reorderedState := reordered.Snapshot()
	require.Same(t, &storage[0], &ring[0])
	require.Equal(t, "56c73a787ac1d227fd8a734f8a44b1e5c8bddbe10e305d5cb0be2a476abcb515", checksum(reorderedState.Lookup))
	for idx, owner := range ring {
		require.Equal(t, 1-initialState.Lookup[idx], owner)
	}
	clear(storage)
	require.Equal(t, adjusted.Snapshot().Lookup, reordered.Snapshot().Lookup)
	// Updating only B must preserve A's adjusted prefix even in reversed order.
	changed, _, err := wlc.Build(reordered, []string{keys[1], keys[0]}, []uint32{2, 1})
	require.NoError(t, err)
	changedState := changed.Snapshot()
	require.Equal(t, []uint32{16, 32}, changedState.Requested)
	require.Equal(t, []uint32{14, 32}, changedState.Enabled)
	require.Equal(t, []uint32{928, 2272}, changedState.Counts)
	require.Equal(t, "54d6c9931c226b6b79daab6fbdaeaaf6cf0d3ec876d91e3b3ba20e677567c995", checksum(changedState.Lookup))
}

// Test_Build_IntervalHistory verifies that updates preserve adjusted prefixes
// and each cell belongs to the nearest preceding active head across the seam.
func Test_Build_IntervalHistory(t *testing.T) {
	keys := []string{"a", "b", "c", "d"}
	checkHistory(t, keys, []string{"b", "d", "a", "c"}, []uint32{1, 3, 5, 0}, [][]uint32{
		{3, 100, 1, 0}, {3, 1, 0, 100}, {3, 0, 0, 0},
		{0, 0, 0, 0}, {0, 0, 0, 0}, {100, 1, 100, 1}, {1, 99, 0, 1},
	})
}

// Test_Build_PartitionedIntervals verifies that sparse heads carry across
// partition boundaries after an empty ring, reordering and removal.
func Test_Build_PartitionedIntervals(t *testing.T) {
	const count = 657
	keys := make([]string, count)
	for idx := range keys {
		keys[idx] = fmt.Sprintf("real-%04d", idx)
	}
	order := slices.Clone(keys)
	slices.Reverse(order)
	first, both, last := make([]uint32, count), make([]uint32, count), make([]uint32, count)
	first[0], both[0], both[count-1], last[count-1] = 1, 1, 2, 2
	checkHistory(t, keys, order, make([]uint32, count), [][]uint32{first, both, last})
}

// Compare the entire ring with a serial walk from the preceding active head.
func checkHistory(t *testing.T, keys, order []string, initial []uint32, history [][]uint32) {
	t.Helper()
	previous, _, err := wlc.Build(nil, keys, initial)
	require.NoError(t, err)
	for _, weights := range history {
		priorState := previous.Snapshot()
		prior := priorState.Lookup
		enabled := priorState.Enabled
		const invalid = ^uint32(0)
		owners := make([]uint32, len(prior))
		for idx := range owners {
			owners[idx] = invalid
		}
		for idx, key := range order {
			position := slices.Index(keys, key)
			if request := 16 * weights[idx]; request != priorState.Requested[position] {
				enabled[position] = request
			}
			for _, head := range priorState.Heads[position][:enabled[position]] {
				owners[head] = uint32(position)
			}
		}
		next, ring, err := wlc.Build(previous, order, weights)
		require.NoError(t, err)
		state := next.Snapshot()
		require.Equal(t, prior, previous.Snapshot().Lookup)
		require.Equal(t, enabled, state.Enabled)
		counts := make([]uint32, len(keys))
		owner := uint32(invalid)
		for idx := range 2 * len(owners) {
			position := idx % len(owners)
			if owners[position] != invalid {
				owner = owners[position]
			}
			if idx < len(owners) {
				continue
			}
			active := state.Active[position/64]&(uint64(1)<<(position%64)) != 0
			if state.Lookup[position] != owner || active != (owners[position] != invalid) {
				t.Fatalf("weights %v: wrong interval at %d", weights, position)
			}
			if owner != invalid {
				counts[owner]++
				if order[ring[position]] != keys[owner] {
					t.Fatalf("weights %v: wrong authored position at %d", weights, position)
				}
			}
		}
		require.Equal(t, counts, state.Counts)
		require.EqualValues(t, len(owners)-len(ring), state.InvalidCells)
		previous = next
	}
}
