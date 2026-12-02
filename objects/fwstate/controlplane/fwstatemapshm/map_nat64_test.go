//go:build linux && (amd64 || arm64)

package fwstatemapshm_test

import (
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm/fwstatemaptest"
)

// Test_Kind_NamesItsTablesAndObjectType verifies that each kind spells its
// name and the object type its map is published as.
func Test_Kind_NamesItsTablesAndObjectType(t *testing.T) {
	require.Equal(t, "v4", fwstatemapshm.KindV4.String())
	require.Equal(t, "fwstate_map_v4", fwstatemapshm.KindV4.ObjectType())
	require.Equal(t, "v6", fwstatemapshm.KindV6.String())
	require.Equal(t, "fwstate_map_v6", fwstatemapshm.KindV6.ObjectType())
	require.Equal(t, "nat64", fwstatemapshm.KindNAT64.String())
	require.Equal(t, "nat64state_map", fwstatemapshm.KindNAT64.ObjectType())
}

// Test_NewMap_BuildsStashThenBothTablesOfANAT64Map verifies that a nat64 map
// builds its object, a stash of the workers' zeroed buffers and a first
// layer in each of its tables, all but the object charged to the object's
// own memory context, and rests at the stable even generation zero.
func Test_NewMap_BuildsStashThenBothTablesOfANAT64Map(t *testing.T) {
	owner := newOwner(32 * datasize.MB)
	config := smallConfig(2)
	config.StashSize = 57

	fwMap := newMap(t, owner, "sessions", fwstatemapshm.KindNAT64, config)

	object := fwMap.Object()
	require.Equal(t, "nat64state_map", shm.String(object.Type[:]))
	require.Equal(t, "sessions", shm.String(object.Name[:]))
	require.Equal(t, uint64(0), fwMap.Generation(), "a fresh map rests at the even generation zero")
	require.Equal(t, uint64(unsafe.Sizeof(layout.FwstateMapNat64Object{})), held(&owner.Agent.MemoryContext), "the agent holds the object alone")

	stash := fwMap.Stash()
	require.Equal(t, uint16(2), stash.WorkerCount)
	require.Equal(t, uint64(57), stash.Size)
	slots := unsafe.Slice(stash.Slots.Get(), stash.WorkerCount)
	buffers := map[*byte]bool{}
	for idx := range slots {
		buffer := slots[idx].Buffer.Get()
		require.Zero(t, uintptr(unsafe.Pointer(buffer))%64, "worker %d's buffer", idx)
		require.Equal(t, make([]byte, roundLine(57)), unsafe.Slice(buffer, roundLine(57)))
		buffers[buffer] = true
	}
	require.Len(t, buffers, 2, "each worker has its own buffer")

	tables := fwMap.Tables()
	require.Len(t, tables, 2, "the lan and the wan table")
	var layers uint64
	for idx, table := range tables {
		head := table.Head.Get()
		require.NotNil(t, head)
		require.True(t, head.Next.IsNil())
		require.True(t, table.Stale.IsNil())
		require.Equal(t, uint32(1024), head.IndexSize, "table %d", idx)
		require.Equal(t, uint32(64), head.ExtraSize, "table %d", idx)
		require.Equal(t, uint16(2), head.WorkerCount, "table %d", idx)
		layers += statemap.LayerStats(head).MemoryUsed
	}
	stashBytes := roundLine(64*2) + 2*roundLine(57)
	require.Equal(t, stashBytes+layers, held(objectContext(fwMap)))
}

// Test_NewMap_BuildsNat64Layers verifies that a nat64 map's layers name the
// keys and the functions of their tables and the session value, and
// fwstate's default index and overflow sizes for sizes left zero.
func Test_NewMap_BuildsNat64Layers(t *testing.T) {
	owner := newOwner(384 * datasize.MB)

	fwMap := newMap(t, owner, "sessions", fwstatemapshm.KindNAT64, fwstatemapshm.Config{WorkerCount: 2})

	cases := []struct {
		table    string
		keySize  uint16
		hash     uint64
		keyEqual uint64
	}{
		{table: "lan", keySize: 40, hash: layout.FwmapHashNat64stateLan, keyEqual: layout.FwmapKeyEqualNat64stateLan},
		{table: "wan", keySize: 16, hash: layout.FwmapHashNat64stateWan, keyEqual: layout.FwmapKeyEqualNat64stateWan},
	}
	for idx, tc := range cases {
		head := fwMap.Tables()[idx].Head.Get()
		require.Equal(t, uint32(fwstatemapshm.DefaultIndexSize), head.IndexSize, tc.table)
		require.Equal(t, uint32(fwstatemapshm.DefaultExtraBucketCount), head.ExtraSize, tc.table)
		require.Equal(t, tc.keySize, head.KeySize, tc.table)
		require.Equal(t, uint16(unsafe.Sizeof(layout.Nat64stateValue{})), head.ValueSize, tc.table)
		got := []uint64{
			uint64(head.HashFnId), uint64(head.KeyEqualFnId), uint64(head.CopyKeyFnId),
			uint64(head.UpdateValueFnId), uint64(head.PromoteValueFnId),
		}
		want := []uint64{tc.hash, tc.keyEqual, layout.FwmapCopyKeyDefault, layout.FwmapUpdateValueNat64state, layout.FwmapPromoteValueNat64state}
		require.Equal(t, want, got, tc.table)
	}
	// The lan key carries two IPv6 addresses and the wan key two IPv4
	// ones, so the lan table is the larger: which of the two is which.
	lan, wan := fwMap.Tables()[0].Head.Get(), fwMap.Tables()[1].Head.Get()
	require.Greater(t, statemap.LayerStats(lan).MemoryUsed, statemap.LayerStats(wan).MemoryUsed)
}

// Test_NewMap_DefaultSizingOfANAT64Map_TakesTheDocumentedRoom verifies that
// a nat64 map of the default sizing takes about 272 MiB of its agent's
// zone, the room the packaged configuration and the upgrade note name for
// one map.
func Test_NewMap_DefaultSizingOfANAT64Map_TakesTheDocumentedRoom(t *testing.T) {
	owner := newOwner(640 * datasize.MB)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	// A zero sizing selects the defaults; the map is freed with the test.
	newMap(t, owner, "sessions", fwstatemapshm.KindNAT64, fwstatemapshm.Config{WorkerCount: 1})

	used := uint64(free - shmalloc.FreeSize(&owner.Agent.BlockAllocator))
	t.Logf("a default-sized map takes %s of its agent's zone", datasize.ByteSize(used))
	// About 272 MiB: its two tables are 232 MiB, and the allocator rounds
	// a map up to its blocks.
	require.GreaterOrEqual(t, used, uint64(256*datasize.MB))
	require.Less(t, used, uint64(288*datasize.MB))
}

// Test_Map_InsertLayer_OfANAT64Map_LandsInBothTables verifies that a layer
// insert prepends a head to each table of a nat64 map, charged to the
// map's own memory context and counting one publication in the generation,
// and that unlinking and freeing an expired layer of each table counts one
// more and returns their bytes to that context, the agent's untouched.
func Test_Map_InsertLayer_OfANAT64Map_LandsInBothTables(t *testing.T) {
	owner := newOwner(16 * datasize.MB)
	fwMap := newMap(t, owner, "sessions", fwstatemapshm.KindNAT64, smallConfig(2))
	var first []*layout.Fwmap
	for _, table := range fwMap.Tables() {
		first = append(first, table.Head.Get())
	}
	agentContext := &owner.Agent.MemoryContext
	agentAllocated, agentFreed := agentContext.BallocSize, agentContext.BfreeSize
	objectBefore := held(objectContext(fwMap))

	require.NoError(t, fwMap.InsertLayer(1024, 64, 2))

	var added uint64
	for idx, table := range fwMap.Tables() {
		head := table.Head.Get()
		require.NotSame(t, first[idx], head, "table %d has a new head", idx)
		require.Same(t, first[idx], head.Next.Get(), "table %d keeps its first layer", idx)
		added += statemap.LayerStats(head).MemoryUsed
	}
	// The publication is bracketed by an increment on either side.
	require.Equal(t, uint64(2), fwMap.Generation())
	require.Equal(t, objectBefore+added, held(objectContext(fwMap)))
	require.Equal(t, agentAllocated, agentContext.BallocSize)

	fwMap.UnlinkStaleLayers(1 << 62)
	require.Equal(t, uint64(4), fwMap.Generation())
	require.Equal(t, uint32(2), fwMap.StaleLayerCount())
	fwMap.FreeStaleLayers()

	require.Zero(t, fwMap.StaleLayerCount())
	require.Equal(t, objectBefore, held(objectContext(fwMap)))
	require.Equal(t, agentAllocated, agentContext.BallocSize)
	require.Equal(t, agentFreed, agentContext.BfreeSize)
}

// Test_Map_InsertLayer_OfANAT64Map_FailureLeavesBothTables verifies that a
// refused layer and an insert refused each of its allocations in turn
// leave both tables of a nat64 map and its generation as they were.
func Test_Map_InsertLayer_OfANAT64Map_FailureLeavesBothTables(t *testing.T) {
	t.Run("refused layer", func(t *testing.T) {
		owner := newOwner(16 * datasize.MB)
		fwMap := newMap(t, owner, "sessions", fwstatemapshm.KindNAT64, smallConfig(2))

		require.ErrorIs(t, fwMap.InsertLayer(1024, 64, 0), fwstatemapshm.ErrInvalidMap)
		require.ErrorIs(t, fwMap.InsertLayer(1<<30+1, 64, 2), fwstatemapshm.ErrInvalidMap)

		for idx, table := range fwMap.Tables() {
			head := table.Head.Get()
			require.True(t, head.Next.IsNil(), "table %d keeps its one layer", idx)
		}
		require.Equal(t, uint64(0), fwMap.Generation())
	})
	t.Run("exhausted insert", func(t *testing.T) {
		owner := newOwner(4 * datasize.MB)
		fwMap := newMap(t, owner, "sessions", fwstatemapshm.KindNAT64, fwstatemapshm.Config{IndexSize: 16, ExtraBucketCount: 4, WorkerCount: 2, StashSize: 57})
		heads := []*layout.Fwmap{fwMap.Tables()[0].Head.Get(), fwMap.Tables()[1].Head.Get()}

		nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
			if err := fwMap.InsertLayer(16, 4, 2); err != nil {
				// The wan layer is built after the lan one: an insert that
				// fails on it has a lan layer built and none published.
				for idx, table := range fwMap.Tables() {
					require.Same(t, heads[idx], table.Head.Get(), "table %d keeps its head", idx)
					require.True(t, table.Head.Get().Next.IsNil(), "table %d grew no layer", idx)
				}
				require.Equal(t, uint64(0), fwMap.Generation())
				return err
			}
			// The expired first layers go, so the new ones are the only
			// layers and hold the first ones' places.
			fwMap.UnlinkStaleLayers(0)
			fwMap.FreeStaleLayers()
			for idx, table := range fwMap.Tables() {
				heads[idx] = table.Head.Get()
			}
			return nil
		})
	})
}

// Test_Map_TablesStats_ReportsEachTableOfANAT64Map verifies that a nat64 map
// reports its two tables, each under the address family its keys are of,
// and that an attached layer lands in both.
func Test_Map_TablesStats_ReportsEachTableOfANAT64Map(t *testing.T) {
	fwMap := newMap(t, newOwner(16*datasize.MB), "sessions", fwstatemapshm.KindNAT64, smallConfig(1))

	// The lan table is keyed by the original IPv6 flow and comes first;
	// the wan table by the translated IPv4 one.
	tables := fwMap.TablesStats()
	require.Len(t, tables, 2)
	require.Equal(t, "ipv6", tables[0].AF)
	require.Equal(t, "ipv4", tables[1].AF)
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
		kind fwstatemapshm.Kind
		af   string
	}{
		{kind: fwstatemapshm.KindV4, af: "ipv4"},
		{kind: fwstatemapshm.KindV6, af: "ipv6"},
	} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			fwMap := newMap(t, newOwner(16*datasize.MB), "state", tc.kind, smallConfig(1))

			tables := fwMap.TablesStats()
			require.Len(t, tables, 1)
			require.Equal(t, tc.af, tables[0].AF)
			require.Equal(t, fwMap.Stats(), tables[0].Stats)
		})
	}
}

// Test_Map_Stats_ReportsTheFirstTableOfANAT64MapAlone verifies that the
// statistics of a nat64 map describe its lan table alone, the layers
// parked in that table counted, as the first of its per-table statistics
// do: the wan table's come by TablesStats, and both tables together by
// StaleLayerCount.
func Test_Map_Stats_ReportsTheFirstTableOfANAT64MapAlone(t *testing.T) {
	fwMap := newMap(t, newOwner(16*datasize.MB), "sessions", fwstatemapshm.KindNAT64, smallConfig(1))
	require.NoError(t, fwMap.InsertLayer(1024, 64, 1))
	// A layer parked in each table.
	fwMap.UnlinkStaleLayers(1 << 62)

	stats := fwMap.Stats()
	tables := fwMap.TablesStats()
	require.Equal(t, tables[0].Stats, stats)
	require.Equal(t, uint32(1), stats.StaleLayerCount, "the lan table's parked layer alone")
	require.Equal(t, uint32(2), fwMap.StaleLayerCount(), "every table's parked layers")
}

// Test_Map_Reclamation_OfANAT64Map_SeesEitherTable verifies that a
// reclamation round of a nat64 map has something to do when either table
// holds a layer to reclaim, and counts the parked layers of both.
func Test_Map_Reclamation_OfANAT64Map_SeesEitherTable(t *testing.T) {
	for _, tc := range []struct {
		table string
		idx   int
	}{
		{table: "lan", idx: 0},
		{table: "wan", idx: 1},
	} {
		t.Run("a layer parked in the "+tc.table+" table alone", func(t *testing.T) {
			const later = 1 << 40
			fwMap := newMap(t, newOwner(16*datasize.MB), "sessions", fwstatemapshm.KindNAT64, smallConfig(1))
			require.NoError(t, fwMap.InsertLayer(1024, 64, 1))
			// Both first layers lie drained behind the heads: a deadline
			// ahead keeps either from being reclaimed.
			for _, table := range fwMap.Tables() {
				table.Head.Get().Next.Get().Counters(1)[0].MaxDeadline = later
			}
			require.False(t, fwMap.HasReclaimable(later-1))

			// A round that moved one table and not the other, once the
			// layer's last deadline passed.
			statemap.UnlinkStale(fwMap.Tables()[tc.idx], later)

			require.True(t, fwMap.HasReclaimable(0), "the parked layer is one to reclaim")
			require.Equal(t, uint32(1), fwMap.StaleLayerCount())
			require.Equal(t, uint32(1), fwMap.TablesStats()[tc.idx].StaleLayerCount)
		})
	}
}

// Test_Map_FirewallStateOperationsRefuseANAT64Map verifies that the
// operations of the firewall-state tables refuse a nat64 map: its tables
// hold sessions, which none of them reads or writes.
func Test_Map_FirewallStateOperationsRefuseANAT64Map(t *testing.T) {
	fwMap := newMap(t, newOwner(16*datasize.MB), "sessions", fwstatemapshm.KindNAT64, smallConfig(1))

	_, _, _, err := fwMap.ReadForward(0, 0, true, 0, 1)
	require.ErrorIs(t, err, fwstatemapshm.ErrNoFirewallState)
	_, _, _, err = fwMap.ReadBackward(0, 0, true, 0, 1)
	require.ErrorIs(t, err, fwstatemapshm.ErrNoFirewallState)
	_, err = fwMap.StashRecords(0)
	require.ErrorIs(t, err, fwstatemapshm.ErrNoFirewallState)
	_, err = fwMap.StashLayout(0)
	require.ErrorIs(t, err, fwstatemapshm.ErrNoFirewallState)
	require.ErrorIs(t, fwstatemaptest.AppendLocalEvents(fwMap, 0, 1), fwstatemapshm.ErrNoFirewallState)
	// A key of the shape the lookup takes, so only the kind can refuse it.
	_, err = fwstatemaptest.LookupState(fwMap, fwstatemapshm.StateKey{
		SrcAddr: make([]byte, 4),
		DstAddr: make([]byte, 4),
	})
	require.ErrorIs(t, err, fwstatemapshm.ErrNoFirewallState)
}
