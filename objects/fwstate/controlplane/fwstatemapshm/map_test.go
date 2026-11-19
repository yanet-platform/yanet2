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
