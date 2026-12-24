//go:build linux && (amd64 || arm64)

package fwstatemapshm_test

import (
	"encoding/binary"
	"math"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// writtenState is a state a worker wrote to a layer's slot: its key's
// ports and last address byte, and its value's times.
type writtenState struct {
	Idx       uint32
	SrcPort   uint16
	UpdatedAt uint64
	TTL       uint64
}

// writeStates stands for the workers of a layer that took its first slots
// and wrote the states to theirs: an IPv4 UDP key from 10.0.0.1 to
// 10.0.0.2:53 and an external value with the TTL in its bit field.
func writeStates(t *testing.T, layer *layout.Fwmap, taken uint32, states ...writtenState) {
	t.Helper()
	var views statemap.Views
	view, err := views.Open(nil, layer)
	require.NoError(t, err)
	defer views.Release(layer)
	for _, state := range states {
		key := (*layout.Fw4StateKey)(view.Key(state.Idx))
		*key = layout.Fw4StateKey{
			Hdr:     layout.FwStateKeyHdr{Proto: 17, SrcPort: state.SrcPort, DstPort: 53},
			SrcAddr: binary.NativeEndian.Uint32([]byte{10, 0, 0, 1}),
			DstAddr: binary.NativeEndian.Uint32([]byte{10, 0, 0, 2}),
		}
		value := (*layout.FwStateValue)(view.Value(state.Idx))
		*value = layout.FwStateValue{External: true, CreatedAt: 1, UpdatedAt: state.UpdatedAt, PacketsForward: 3}
		var ttl [8]byte
		binary.LittleEndian.PutUint64(ttl[:], state.TTL)
		copy(value.Bits2[:], ttl[:])
	}
	layer.KeyCursor = taken
}

// Test_DecodeValue_ReadsTTLBitField verifies that a value's first word,
// as the C producer lays it out on the supported ABIs, decodes to its
// external flag, its TCP flags and its 48-bit TTL unchanged.
//
// The bytes are those the C test of the bit field asserts: the external
// flag and every flag bit set around a TTL whose bytes all differ, and the
// largest TTL alone.
func Test_DecodeValue_ReadsTTLBitField(t *testing.T) {
	cases := []struct {
		name  string
		first [8]byte
		want  fwstatemapshm.StateValue
	}{
		{
			name:  "distinct ttl bytes between set neighbours",
			first: [8]byte{0x01, 0xff, 0xf6, 0xe5, 0xd4, 0xc3, 0xb2, 0xa1},
			want:  fwstatemapshm.StateValue{External: true, Flags: 0xff, LastTTL: 0xa1b2c3d4e5f6},
		},
		{
			name:  "largest ttl",
			first: [8]byte{0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
			want:  fwstatemapshm.StateValue{LastTTL: layout.FwstateTtl48Max},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw [unsafe.Sizeof(layout.FwStateValue{})]byte
			copy(raw[:], tc.first[:])

			decoded := fwstatemapshm.DecodeValue((*layout.FwStateValue)(unsafe.Pointer(&raw)))

			require.Equal(t, tc.want, decoded)
		})
	}
}

// Test_Map_ReadForward_SkipsUnwrittenAndExpired verifies that a forward
// read walks the slots the workers took, skipping slots never written and,
// unless asked for, states expired at the read's time, and resumes where
// a batch ended.
func Test_Map_ReadForward_SkipsUnwrittenAndExpired(t *testing.T) {
	owner := newOwner(16 * datasize.MB)
	fwMap := newMap(t, owner, "state", fwstatemapshm.KindV4, smallConfig(1))
	writeStates(t, fwMap.Table().Head.Get(), 4,
		writtenState{Idx: 0, SrcPort: 1000, UpdatedAt: 100, TTL: 50},
		writtenState{Idx: 1, SrcPort: 1001, UpdatedAt: 100, TTL: 10},
		writtenState{Idx: 3, SrcPort: 1003, UpdatedAt: 100, TTL: layout.FwstateTtl48Max},
	)
	const now = 120

	cases := []struct {
		name           string
		index          int64
		includeExpired bool
		count          uint32
		wantIdx        []uint32
		wantExpired    []bool
		wantNext       int64
		wantMore       bool
	}{
		{name: "live states", count: 10, wantIdx: []uint32{0, 3}, wantExpired: []bool{false, false}, wantNext: 4},
		{name: "expired included", includeExpired: true, count: 10, wantIdx: []uint32{0, 1, 3}, wantExpired: []bool{false, true, false}, wantNext: 4},
		{name: "first batch", count: 1, wantIdx: []uint32{0}, wantExpired: []bool{false}, wantNext: 1, wantMore: true},
		{name: "resumed batch", index: 1, count: 10, wantIdx: []uint32{3}, wantExpired: []bool{false}, wantNext: 4},
		{name: "past the slots taken", index: 4, count: 10, wantNext: 4},
		{name: "before the first slot", index: -1, count: 10, wantNext: -1},
		{name: "no entries asked", index: 2, count: 0, wantNext: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries, next, more, err := fwMap.ReadForward(0, tc.index, tc.includeExpired, now, tc.count)

			require.NoError(t, err)
			var idx []uint32
			var expired []bool
			for _, entry := range entries {
				idx = append(idx, entry.Idx)
				expired = append(expired, entry.Expired)
			}
			require.Equal(t, tc.wantIdx, idx)
			require.Equal(t, tc.wantExpired, expired)
			require.Equal(t, tc.wantNext, next)
			require.Equal(t, tc.wantMore, more)
		})
	}
}

// Test_Map_ReadBackward_ClampsAndDescends verifies that a backward read
// starts from the last slot taken when asked past it and walks down to the
// first, reporting no more once it passed it.
func Test_Map_ReadBackward_ClampsAndDescends(t *testing.T) {
	owner := newOwner(16 * datasize.MB)
	fwMap := newMap(t, owner, "state", fwstatemapshm.KindV4, smallConfig(1))
	writeStates(t, fwMap.Table().Head.Get(), 3,
		writtenState{Idx: 0, SrcPort: 1000, UpdatedAt: 100, TTL: 50},
		writtenState{Idx: 1, SrcPort: 1001, UpdatedAt: 100, TTL: 50},
		writtenState{Idx: 2, SrcPort: 1002, UpdatedAt: 100, TTL: 50},
	)

	entries, next, more, err := fwMap.ReadBackward(0, math.MaxInt64, false, 120, 2)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, []uint32{2, 1}, []uint32{entries[0].Idx, entries[1].Idx})
	require.Equal(t, int64(0), next)
	require.True(t, more)

	entries, next, more, err = fwMap.ReadBackward(0, next, false, 120, 2)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, uint32(0), entries[0].Idx)
	require.Equal(t, int64(-1), next)
	require.False(t, more)
}

// Test_Map_ReadForward_DecodesStates verifies that a read returns each
// state's key with its addresses copied and its value with the TTL and
// the expiry the value implies.
func Test_Map_ReadForward_DecodesStates(t *testing.T) {
	owner := newOwner(16 * datasize.MB)
	fwMap := newMap(t, owner, "state", fwstatemapshm.KindV4, smallConfig(1))
	writeStates(t, fwMap.Table().Head.Get(), 1, writtenState{Idx: 0, SrcPort: 1000, UpdatedAt: 100, TTL: 0xa1b2c3d4e5f6})

	entries, _, _, err := fwMap.ReadForward(0, 0, false, 120, 1)

	require.NoError(t, err)
	require.Equal(t, []fwstatemapshm.CursorEntry{{
		Key: fwstatemapshm.StateKey{Proto: 17, SrcPort: 1000, DstPort: 53, SrcAddr: []byte{10, 0, 0, 1}, DstAddr: []byte{10, 0, 0, 2}},
		Value: fwstatemapshm.StateValue{
			External: true, LastTTL: 0xa1b2c3d4e5f6, CreatedAt: 1, UpdatedAt: 100, PacketsForward: 3,
		},
	}}, entries)
	require.Equal(t, uint64(100+0xa1b2c3d4e5f6), entries[0].Value.ExpiresAt())
}

// Test_Map_ReadForward_CapsBatch verifies that a read asked for more than
// the batch cap returns the cap's worth of states and more to follow.
func Test_Map_ReadForward_CapsBatch(t *testing.T) {
	owner := newOwner(64 * datasize.MB)
	fwMap := newMap(t, owner, "state", fwstatemapshm.KindV4, fwstatemapshm.Config{IndexSize: 1 << 14, WorkerCount: 1})
	states := make([]writtenState, fwstatemapshm.MaxCursorBatch+1)
	for idx := range states {
		states[idx] = writtenState{Idx: uint32(idx), SrcPort: uint16(idx), UpdatedAt: 100, TTL: 50}
	}
	writeStates(t, fwMap.Table().Head.Get(), uint32(len(states)), states...)

	entries, next, more, err := fwMap.ReadForward(0, 0, false, 120, 2*fwstatemapshm.MaxCursorBatch)

	require.NoError(t, err)
	require.Len(t, entries, fwstatemapshm.MaxCursorBatch)
	require.Equal(t, int64(fwstatemapshm.MaxCursorBatch), next)
	require.True(t, more)
}

// Test_Map_ReadForward_RefusesMissingLayer verifies that a read of a layer
// the chain does not have is refused as an invalid map, and that a deeper
// layer the chain has is read.
func Test_Map_ReadForward_RefusesMissingLayer(t *testing.T) {
	owner := newOwner(16 * datasize.MB)
	fwMap := newMap(t, owner, "state", fwstatemapshm.KindV4, smallConfig(1))
	writeStates(t, fwMap.Table().Head.Get(), 1, writtenState{Idx: 0, SrcPort: 1000, UpdatedAt: 100, TTL: 50})
	require.NoError(t, fwMap.InsertLayer(1024, 64, 1))

	_, _, _, err := fwMap.ReadForward(2, 0, false, 120, 10)
	require.ErrorIs(t, err, fwstatemapshm.ErrInvalidMap)
	_, _, _, err = fwMap.ReadBackward(2, 0, false, 120, 10)
	require.ErrorIs(t, err, fwstatemapshm.ErrInvalidMap)

	entries, _, _, err := fwMap.ReadForward(1, 0, false, 120, 10)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

// Test_Map_Stats_ReportsHeadAndStaleLayers verifies that a map's stats
// are its head layer's, with the layers awaiting release counted.
func Test_Map_Stats_ReportsHeadAndStaleLayers(t *testing.T) {
	owner := newOwner(16 * datasize.MB)
	fwMap := newMap(t, owner, "state", fwstatemapshm.KindV6, smallConfig(2))
	require.NoError(t, fwMap.InsertLayer(2048, 64, 2))
	head := fwMap.Table().Head.Get()
	head.Counters(2)[1] = layout.FwmapCounter{MaxChain: 3, TotalElements: 5, MaxDeadline: 9}
	fwMap.UnlinkStaleLayers(10)

	stats := fwMap.Stats()

	require.Equal(t, fwstatemapshm.Stats{Stats: statemap.LayerStats(head), StaleLayerCount: 1}, stats)
	require.Equal(t, uint32(2048), stats.IndexSize)
	require.Equal(t, uint64(5), stats.TotalElements)
	require.Equal(t, uint32(1), stats.LayerCount)
	fwMap.FreeStaleLayers()
}

// Test_Map_StashLayout_SeparatesWorkers verifies that each worker's slot
// header and buffer lie on their own cache lines, and that a worker the
// stash has no slot for is refused.
func Test_Map_StashLayout_SeparatesWorkers(t *testing.T) {
	owner := newOwner(16 * datasize.MB)
	fwMap := newMap(t, owner, "state", fwstatemapshm.KindV4, smallConfig(2))

	first, err := fwMap.StashLayout(0)
	require.NoError(t, err)
	second, err := fwMap.StashLayout(1)
	require.NoError(t, err)

	for _, address := range []uintptr{first.SlotAddress, first.RecordsAddress, second.SlotAddress, second.RecordsAddress} {
		require.Zero(t, address%64)
	}
	require.Equal(t, uintptr(64), second.SlotAddress-first.SlotAddress)
	require.NotEqual(t, first.RecordsAddress, second.RecordsAddress)
	require.Equal(t, uint64(fwstatemapshm.DefaultStashSize), first.StashSize)
	_, err = fwMap.StashLayout(2)
	require.ErrorIs(t, err, fwstatemapshm.ErrInvalidMap)
	_, err = fwMap.StashRecords(2)
	require.ErrorIs(t, err, fwstatemapshm.ErrInvalidMap)
}

// Test_Map_TablesStats_ReportsEachTableOfANAT64Map verifies that a nat64 map
// reports its two tables, each under the address family its keys are of,
// that an attached layer lands in both and that each table counts the
// layers parked awaiting their release.
func Test_Map_TablesStats_ReportsEachTableOfANAT64Map(t *testing.T) {
	fwMap := newMap(t, newOwner(16*datasize.MB), "sessions", fwstatemapshm.KindNAT64, smallConfig(1))

	// The lan table is keyed by the original IPv6 flow and comes first;
	// the wan table by the translated IPv4 one.
	tables := fwMap.TablesStats()
	require.Len(t, tables, 2)
	require.Equal(t, "ipv6", tables[0].Family)
	require.Equal(t, "ipv4", tables[1].Family)
	for idx, table := range tables {
		require.Equal(t, uint32(1024), table.IndexSize, "table %d", idx)
		require.Equal(t, uint32(1), table.LayerCount, "table %d", idx)
		require.Equal(t, uint32(0), table.StaleLayerCount, "table %d", idx)
	}
	require.Greater(t, tables[0].MemoryUsed, tables[1].MemoryUsed, "the lan key is the larger")

	require.NoError(t, fwMap.InsertLayer(2048, 128, 1))
	tables = fwMap.TablesStats()
	for idx, table := range tables {
		require.Equal(t, uint32(2048), table.IndexSize, "table %d", idx)
		require.Equal(t, uint32(2), table.LayerCount, "table %d", idx)
		require.Equal(t, uint32(0), table.StaleLayerCount, "table %d", idx)
	}
	// Each table counts the layers parked awaiting their release.
	fwMap.UnlinkStaleLayers(1 << 62)
	tables = fwMap.TablesStats()
	for idx, table := range tables {
		require.Equal(t, uint32(1), table.StaleLayerCount, "table %d", idx)
		require.Equal(t, uint32(1), table.LayerCount, "table %d", idx)
	}
}

// Test_Map_TablesStats_ReportsOneTableOfAFamilyMap verifies that a map of one
// address family reports its one table under that family.
func Test_Map_TablesStats_ReportsOneTableOfAFamilyMap(t *testing.T) {
	for _, tc := range []struct {
		kind   fwstatemapshm.Kind
		family string
	}{
		{kind: fwstatemapshm.KindV4, family: "ipv4"},
		{kind: fwstatemapshm.KindV6, family: "ipv6"},
	} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			fwMap := newMap(t, newOwner(16*datasize.MB), "state", tc.kind, smallConfig(1))

			tables := fwMap.TablesStats()
			require.Len(t, tables, 1)
			require.Equal(t, tc.family, tables[0].Family)
			require.Equal(t, uint32(1024), tables[0].IndexSize, "the head of the one table")
		})
	}
}

// Test_Map_Stats_ReportsTheFirstTableOfANAT64MapAlone verifies that the
// statistics of a nat64 map describe its lan table alone, the layers
// parked in that table counted, while the stale layer count of the whole
// map counts the layers parked in both.
func Test_Map_Stats_ReportsTheFirstTableOfANAT64MapAlone(t *testing.T) {
	fwMap := newMap(t, newOwner(16*datasize.MB), "sessions", fwstatemapshm.KindNAT64, smallConfig(1))
	require.NoError(t, fwMap.InsertLayer(1024, 64, 1))
	// A layer parked in each table.
	fwMap.UnlinkStaleLayers(1 << 62)

	stats := fwMap.Stats()
	require.Equal(t, uint32(1024), stats.IndexSize, "the head of the lan table")
	require.Equal(t, uint32(1), stats.LayerCount, "the live layers of the lan table")
	require.Equal(t, uint32(1), stats.StaleLayerCount, "the lan table's parked layer alone")
	require.Equal(t, uint32(2), fwMap.StaleLayerCount(), "every table's parked layers")
	// The lan key is the larger, so the size tells the two tables apart.
	require.Greater(
		t, stats.MemoryUsed, fwMap.TablesStats()[1].MemoryUsed,
		"the lan table's memory alone",
	)
}

// Test_Map_FirewallStateReads_RefuseANAT64Map verifies that the cursor
// reads and the stash reads of the firewall-state tables refuse a nat64
// map: its tables hold sessions, which none of them reads.
func Test_Map_FirewallStateReads_RefuseANAT64Map(t *testing.T) {
	fwMap := newMap(t, newOwner(16*datasize.MB), "sessions", fwstatemapshm.KindNAT64, smallConfig(1))

	_, _, _, err := fwMap.ReadForward(0, 0, true, 0, 1)
	require.ErrorIs(t, err, fwstatemapshm.ErrNoFirewallState)
	_, _, _, err = fwMap.ReadBackward(0, 0, true, 0, 1)
	require.ErrorIs(t, err, fwstatemapshm.ErrNoFirewallState)
	_, err = fwMap.StashRecords(0)
	require.ErrorIs(t, err, fwstatemapshm.ErrNoFirewallState)
	_, err = fwMap.StashLayout(0)
	require.ErrorIs(t, err, fwstatemapshm.ErrNoFirewallState)
}
