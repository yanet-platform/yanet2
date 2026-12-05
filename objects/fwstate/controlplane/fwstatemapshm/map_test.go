//go:build linux && (amd64 || arm64)

package fwstatemapshm_test

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// ownerMemory is a test agent's memory before its arena: a dataplane zone
// header whose object table names every map type, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Objects [3]layout.DpObject
	Agent   layout.Agent
}

// newOwner returns an agent over an arena of about size bytes serving a
// dataplane that knows every map type, all in one block of Go memory the
// relative pointers stay within.
func newOwner(size datasize.ByteSize) *agent.Agent {
	backing := make([]byte, size.Bytes())
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Objects[0].Name[:], "fwstate_map_v4")
	shm.CopyString(memory.Objects[1].Name[:], "fwstate_map_v6")
	shm.CopyString(memory.Objects[2].Name[:], "nat64state_map")
	memory.Dp.ObjectCount = uint64(len(memory.Objects))
	memory.Dp.DpObjects.Set(&memory.Objects[0])

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// smallConfig sizes a map of a 1,024-entry index, 64 overflow buckets and
// the workers' default stashes.
func smallConfig(workers uint16) fwstatemapshm.Config {
	return fwstatemapshm.Config{IndexSize: 1024, ExtraBucketCount: 64, WorkerCount: workers}
}

// newMap returns a map the owner built, freed when the test ends.
func newMap(t *testing.T, owner *agent.Agent, name string, kind fwstatemapshm.Kind, config fwstatemapshm.Config) *fwstatemapshm.Map {
	t.Helper()
	fwMap, err := fwstatemapshm.NewMap(owner, name, kind, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fwMap.Free()) })
	return fwMap
}

// held returns the bytes a memory context holds.
func held(context *layout.MemoryContext) uint64 {
	return context.BallocSize - context.BfreeSize
}

// objectContext returns the memory context of a map's object.
func objectContext(fwMap *fwstatemapshm.Map) *layout.MemoryContext {
	return &fwMap.Object().Entity.MemoryContext
}

// requireAgentAsFound fails unless the agent holds the free bytes it held
// before, no memory context and no hold.
func requireAgentAsFound(t *testing.T, owner *agent.Agent, free uintptr) {
	t.Helper()
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
	require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
	require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
}

// roundLine rounds a size up to the cache line.
func roundLine(size uint64) uint64 {
	return (size + 63) &^ 63
}

// Test_NewMap_BuildsStashThenFirstLayer verifies that a map builds its
// object, a stash of cache-line aligned, zeroed slot headers and worker
// buffers of the asked size rounded up to the cache line, and a first
// layer of its family, all but the object charged to the object's own
// memory context, at generation one.
func Test_NewMap_BuildsStashThenFirstLayer(t *testing.T) {
	cases := []struct {
		kind      fwstatemapshm.Kind
		stash     uint64
		wantStash uint64
		workers   uint16
	}{
		{kind: fwstatemapshm.KindV4, stash: 0, wantStash: 3648, workers: 1},
		{kind: fwstatemapshm.KindV6, stash: 0, wantStash: 3648, workers: 2},
		{kind: fwstatemapshm.KindV4, stash: 57, wantStash: 57, workers: 2},
		{kind: fwstatemapshm.KindV6, stash: 3648, wantStash: 3648, workers: 8},
		{kind: fwstatemapshm.KindV4, stash: 1 << 20, wantStash: 1 << 20, workers: 2},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s stash of %d bytes on %d workers", tc.kind, tc.stash, tc.workers), func(t *testing.T) {
			owner := newOwner(32 * datasize.MB)
			config := smallConfig(tc.workers)
			config.StashSize = tc.stash

			fwMap := newMap(t, owner, "state", tc.kind, config)

			object := fwMap.Object()
			require.Equal(t, tc.kind.ObjectType(), shm.String(object.Type[:]))
			require.Equal(t, "state", shm.String(object.Name[:]))
			require.Equal(t, uint64(1), fwMap.Generation())
			require.Equal(t, uint64(unsafe.Sizeof(layout.FwstateMapV4Object{})), held(&owner.Agent.MemoryContext), "the agent holds the object alone")

			stash := fwMap.Stash()
			require.Equal(t, tc.workers, stash.WorkerCount)
			require.Equal(t, tc.wantStash, stash.Size)
			slots := unsafe.Slice(stash.Slots.Get(), stash.WorkerCount)
			require.Zero(t, uintptr(unsafe.Pointer(&slots[0]))%64)
			buffers := map[*byte]bool{}
			for idx := range slots {
				buffer := slots[idx].Buffer.Get()
				require.Zero(t, uintptr(unsafe.Pointer(buffer))%64, "worker %d's buffer", idx)
				require.Equal(t, make([]byte, roundLine(tc.wantStash)), unsafe.Slice(buffer, roundLine(tc.wantStash)))
				require.Zero(t, slots[idx].Count)
				buffers[buffer] = true
			}
			require.Len(t, buffers, int(tc.workers), "each worker has its own buffer")

			head := fwMap.Table().Head.Get()
			require.NotNil(t, head)
			require.True(t, head.Next.IsNil())
			require.True(t, fwMap.Table().Stale.IsNil())
			require.Equal(t, uint32(1024), head.IndexSize)
			require.Equal(t, uint32(64), head.ExtraSize)
			require.Equal(t, tc.workers, head.WorkerCount)
			stashBytes := roundLine(64*uint64(tc.workers)) + uint64(tc.workers)*roundLine(tc.wantStash)
			require.Equal(t, stashBytes+statemap.LayerStats(head).MemoryUsed, held(objectContext(fwMap)))
		})
	}
}

// Test_NewMap_BuildsFamilyLayers verifies that a map's layers name the
// keys and functions of its family, fwstate's value and functions, and
// fwstate's default index and overflow sizes for sizes left zero.
func Test_NewMap_BuildsFamilyLayers(t *testing.T) {
	cases := []struct {
		kind     fwstatemapshm.Kind
		keySize  uint16
		keyEqual uint64
		copyKey  uint64
	}{
		{kind: fwstatemapshm.KindV4, keySize: 16, keyEqual: layout.FwmapKeyEqualFw4, copyKey: layout.FwmapCopyKeyFw4},
		{kind: fwstatemapshm.KindV6, keySize: 40, keyEqual: layout.FwmapKeyEqualFw6, copyKey: layout.FwmapCopyKeyFw6},
	}
	for _, tc := range cases {
		t.Run(tc.kind.String(), func(t *testing.T) {
			owner := newOwner(384 * datasize.MB)

			fwMap := newMap(t, owner, "state", tc.kind, fwstatemapshm.Config{WorkerCount: 2})

			head := fwMap.Table().Head.Get()
			require.Equal(t, uint32(fwstatemapshm.DefaultIndexSize), head.IndexSize)
			require.Equal(t, uint32(fwstatemapshm.DefaultExtraBucketCount), head.ExtraSize)
			require.Equal(t, tc.keySize, head.KeySize)
			require.Equal(t, uint16(40), head.ValueSize)
			got := []uint64{
				uint64(head.HashFnId), uint64(head.KeyEqualFnId), uint64(head.CopyKeyFnId),
				uint64(head.UpdateValueFnId), uint64(head.PromoteValueFnId),
			}
			want := []uint64{layout.FwmapHashFnv1a, tc.keyEqual, tc.copyKey, layout.FwmapUpdateValueFwstate, layout.FwmapPromoteValueFwstate}
			require.Equal(t, want, got)
		})
	}
}

// Test_NewMap_RefusesBeforeAllocating verifies that a bad name, an
// unknown kind, no workers, a stash outside its bounds and a layer the
// table cannot take are refused before anything is allocated.
func Test_NewMap_RefusesBeforeAllocating(t *testing.T) {
	cases := []struct {
		name    string
		mapName string
		kind    fwstatemapshm.Kind
		config  fwstatemapshm.Config
		want    error
	}{
		{name: "name too long", mapName: strings.Repeat("m", 80), config: smallConfig(1), want: cpconfig.ErrInvalidName},
		{name: "name with a NUL", mapName: "m\x00", config: smallConfig(1), want: cpconfig.ErrInvalidName},
		{name: "unknown kind", kind: 3, config: smallConfig(1), want: fwstatemapshm.ErrInvalidMap},
		{name: "no workers", config: smallConfig(0), want: fwstatemapshm.ErrInvalidMap},
		{name: "stash below one record", config: fwstatemapshm.Config{WorkerCount: 1, StashSize: 56}, want: fwstatemapshm.ErrInvalidMap},
		{name: "stash above 1 MiB", config: fwstatemapshm.Config{WorkerCount: 1, StashSize: 1<<20 + 1}, want: fwstatemapshm.ErrInvalidMap},
		{name: "index rounding above 2^30", config: fwstatemapshm.Config{WorkerCount: 1, IndexSize: 1<<30 + 1}, want: fwstatemapshm.ErrInvalidMap},
		{name: "overflow buckets above 2^20", config: fwstatemapshm.Config{WorkerCount: 1, ExtraBucketCount: 1<<20 + 1}, want: fwstatemapshm.ErrInvalidMap},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner(datasize.MB)
			name := tc.mapName
			if name == "" {
				name = "state"
			}

			fwMap, err := fwstatemapshm.NewMap(owner, name, tc.kind, tc.config)

			require.ErrorIs(t, err, tc.want)
			require.Nil(t, fwMap)
			require.Zero(t, owner.Agent.MemoryContext.BallocCount)
		})
	}
}

// Test_NewMap_FailsEachAllocation verifies that a map build refused each
// of its allocations in turn fails as exhausted and gives the agent back
// every byte, its memory contexts unlinked.
func Test_NewMap_FailsEachAllocation(t *testing.T) {
	for _, kind := range []fwstatemapshm.Kind{fwstatemapshm.KindV4, fwstatemapshm.KindV6, fwstatemapshm.KindNAT64} {
		t.Run(kind.String(), func(t *testing.T) {
			owner := newOwner(4 * datasize.MB)
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

			nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
				fwMap, err := fwstatemapshm.NewMap(owner, "state", kind, fwstatemapshm.Config{IndexSize: 16, ExtraBucketCount: 4, WorkerCount: 2, StashSize: 57})
				if err != nil {
					return err
				}
				return fwMap.Free()
			})

			requireAgentAsFound(t, owner, free)
		})
	}
}

// Test_Map_InsertLayer_ChargesObjectContext verifies that a layer insert
// prepends a head charged to the map's own memory context, counting one
// generation, and that unlinking and freeing an expired layer counts one
// more and returns its bytes to that context, the agent's untouched.
func Test_Map_InsertLayer_ChargesObjectContext(t *testing.T) {
	owner := newOwner(16 * datasize.MB)
	fwMap := newMap(t, owner, "state", fwstatemapshm.KindV4, smallConfig(2))
	first := fwMap.Table().Head.Get()
	agentContext := &owner.Agent.MemoryContext
	agentAllocated, agentFreed := agentContext.BallocSize, agentContext.BfreeSize
	objectBefore := held(objectContext(fwMap))

	require.NoError(t, fwMap.InsertLayer(1024, 64, 2))

	head := fwMap.Table().Head.Get()
	require.NotSame(t, first, head)
	require.Same(t, first, head.Next.Get())
	require.Equal(t, uint64(2), fwMap.Generation())
	require.Equal(t, objectBefore+statemap.LayerStats(head).MemoryUsed, held(objectContext(fwMap)))
	require.Equal(t, agentAllocated, agentContext.BallocSize)

	fwMap.UnlinkStaleLayers(1 << 62)
	require.Equal(t, uint64(3), fwMap.Generation())
	require.Equal(t, uint32(1), fwMap.StaleLayerCount())
	fwMap.FreeStaleLayers()

	require.Zero(t, fwMap.StaleLayerCount())
	require.Equal(t, objectBefore, held(objectContext(fwMap)))
	require.Equal(t, agentAllocated, agentContext.BallocSize)
	require.Equal(t, agentFreed, agentContext.BfreeSize)
}

// Test_Map_InsertLayer_FailureLeavesChain verifies that a refused layer and
// an insert refused each of its allocations in turn leave the map's chain
// and generation as they were.
func Test_Map_InsertLayer_FailureLeavesChain(t *testing.T) {
	t.Run("refused layer", func(t *testing.T) {
		owner := newOwner(16 * datasize.MB)
		fwMap := newMap(t, owner, "state", fwstatemapshm.KindV6, smallConfig(2))
		head := fwMap.Table().Head.Get()

		require.ErrorIs(t, fwMap.InsertLayer(1024, 64, 0), fwstatemapshm.ErrInvalidMap)
		require.ErrorIs(t, fwMap.InsertLayer(1<<30+1, 64, 2), fwstatemapshm.ErrInvalidMap)

		require.Same(t, head, fwMap.Table().Head.Get())
		require.True(t, head.Next.IsNil())
		require.Equal(t, uint64(1), fwMap.Generation())
	})
	t.Run("exhausted insert", func(t *testing.T) {
		owner := newOwner(4 * datasize.MB)
		fwMap := newMap(t, owner, "state", fwstatemapshm.KindV4, fwstatemapshm.Config{IndexSize: 16, ExtraBucketCount: 4, WorkerCount: 2, StashSize: 57})
		head := fwMap.Table().Head.Get()

		nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
			if err := fwMap.InsertLayer(16, 4, 2); err != nil {
				require.Same(t, head, fwMap.Table().Head.Get())
				require.Equal(t, uint64(1), fwMap.Generation())
				return err
			}
			// The expired first layer goes, so the new one is the only
			// layer and holds the first one's place.
			fwMap.UnlinkStaleLayers(0)
			fwMap.FreeStaleLayers()
			head = fwMap.Table().Head.Get()
			return nil
		})
	})
}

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
// layer in each of its tables, in the order of the object's fields, all but
// the object charged to the object's own memory context, and rests at the
// stable even generation zero.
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
	// The tables are the object's own fields, the lan one first: the
	// dataplane reads them by their fields.
	nat64 := (*layout.FwstateMapNat64Object)(unsafe.Pointer(object))
	require.Same(t, &nat64.Lan, tables[0], "the lan table comes first")
	require.Same(t, &nat64.Wan, tables[1], "then the wan table")
	require.Same(t, &nat64.Stash, stash, "the stash is the object's own")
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
// a nat64 map of the default sizing takes about 240 MiB of its agent's
// zone, the room the packaged configuration and the upgrade note name for
// one map.
func Test_NewMap_DefaultSizingOfANAT64Map_TakesTheDocumentedRoom(t *testing.T) {
	owner := newOwner(512 * datasize.MB)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	// A zero sizing selects the defaults; the map is freed with the test.
	newMap(t, owner, "sessions", fwstatemapshm.KindNAT64, fwstatemapshm.Config{WorkerCount: 1})

	used := uint64(free - shmalloc.FreeSize(&owner.Agent.BlockAllocator))
	t.Logf("a default-sized map takes %s of its agent's zone", datasize.ByteSize(used))
	// About 240 MiB: its two tables are 216 MiB, and the allocator rounds
	// a map up to its blocks.
	require.GreaterOrEqual(t, used, uint64(224*datasize.MB))
	require.Less(t, used, uint64(256*datasize.MB))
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

// Test_Map_Free_ReturnsTheLayersParkedInEachTable verifies that a freed map
// gives its agent back every byte it took, a layer parked behind the head
// of each of its tables included, and frees nothing more on a second call.
func Test_Map_Free_ReturnsTheLayersParkedInEachTable(t *testing.T) {
	for _, kind := range []fwstatemapshm.Kind{fwstatemapshm.KindV4, fwstatemapshm.KindV6, fwstatemapshm.KindNAT64} {
		t.Run(kind.String(), func(t *testing.T) {
			owner := newOwner(16 * datasize.MB)
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			// The test frees the map itself, so it does not use the
			// newMap helper, whose cleanup would repeat the free.
			fwMap, err := fwstatemapshm.NewMap(owner, "state", kind, smallConfig(1))
			require.NoError(t, err)
			require.NoError(t, fwMap.InsertLayer(1024, 64, 1))
			// A layer parked behind the head of each table.
			fwMap.UnlinkStaleLayers(1 << 62)
			require.Equal(t, uint32(len(fwMap.Tables())), fwMap.StaleLayerCount())
			require.Less(t, shmalloc.FreeSize(&owner.Agent.BlockAllocator), free)

			require.NoError(t, fwMap.Free())
			require.NoError(t, fwMap.Free(), "a freed map is not freed again")

			requireAgentAsFound(t, owner, free)
		})
	}
}
