//go:build linux && (amd64 || arm64)

package ringshm_test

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
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// cacheLine is the cache line the views were generated for: one half of a
// worker's metadata fills it.
const cacheLine = unsafe.Sizeof(layout.RingWorkerPublished{})

// largestBlock is the allocator's largest block, the largest data area.
const largestBlock = uint32(layout.MemoryBlockAllocatorMaxSize)

// ownerMemory is a test agent's memory before its arena: a dataplane zone
// header whose object table names the ring, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Objects [1]layout.DpObject
	Agent   layout.Agent
}

// newOwner returns an agent over an arena of about size bytes serving a
// dataplane of that many workers that knows the ring, all in one block of
// Go memory the relative pointers stay within.
func newOwner(size datasize.ByteSize, workers uint64) *agent.Agent {
	backing := make([]byte, size.Bytes())
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Objects[0].Name[:], ringshm.ObjectType)
	memory.Dp.ObjectCount = uint64(len(memory.Objects))
	memory.Dp.DpObjects.Set(&memory.Objects[0])
	memory.Dp.WorkerCount = workers

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// held returns the bytes a memory context holds.
func held(context *layout.MemoryContext) uint64 {
	return context.BallocSize - context.BfreeSize
}

// requireAgentAsFound fails unless the agent holds the free bytes it held
// before, no memory context and no hold.
func requireAgentAsFound(t *testing.T, owner *agent.Agent, free uintptr) {
	t.Helper()
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
	require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
	require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
}

// Test_NewRing_BuildsWorkerRings verifies that a ring builds one empty,
// cache-line aligned ring per dataplane worker, each over its own zeroed
// data area, with the size, mask, eviction chunk and publish batch the
// writer starts from; the object is charged to the agent, the metadata and
// the areas to the object.
func Test_NewRing_BuildsWorkerRings(t *testing.T) {
	cases := []struct {
		capacity     uint32
		publishBatch uint32
		workers      uint64
		evictChunk   uint32
	}{
		{capacity: 8, publishBatch: 1, workers: 1, evictChunk: 0},
		{capacity: 32, publishBatch: 8, workers: 2, evictChunk: 0},
		{capacity: 64, publishBatch: 8, workers: 2, evictChunk: 4},
		{capacity: 4096, publishBatch: 1024, workers: 3, evictChunk: 256},
		{capacity: 128 << 10, publishBatch: 8, workers: 2, evictChunk: 4096},
		{capacity: largestBlock, publishBatch: 8, workers: 1, evictChunk: 4096},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d bytes on %d workers", tc.capacity, tc.workers), func(t *testing.T) {
			owner := newOwner(datasize.ByteSize(tc.capacity)*datasize.ByteSize(tc.workers)+8*datasize.MB, tc.workers)

			ring, err := ringshm.NewRing(owner, "capture", tc.capacity, tc.publishBatch)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, ring.Free()) })

			object := ring.Object()
			require.Equal(t, ringshm.ObjectType, shm.String(object.Type[:]))
			require.Equal(t, "capture", shm.String(object.Name[:]))
			require.Equal(t, "capture", ring.Name())
			require.Equal(t, tc.capacity, ring.Capacity())
			require.Equal(t, tc.publishBatch, ring.PublishBatch())
			require.Equal(t, uint64(unsafe.Sizeof(layout.RingObject{})), held(&owner.Agent.MemoryContext), "the agent holds the object alone")
			workers := ring.Workers()
			require.Len(t, workers, int(tc.workers))
			require.Equal(t,
				uint64(unsafe.Sizeof(layout.RingWorker{}))*tc.workers+uint64(tc.capacity)*tc.workers,
				held(&object.Entity.MemoryContext),
				"the object holds the metadata and the areas",
			)
			areas := map[*byte]bool{}
			for idx := range workers {
				worker := &workers[idx]
				require.Zero(t, uintptr(unsafe.Pointer(worker))%cacheLine, "worker %d's metadata", idx)
				local := &worker.Local
				require.Equal(t,
					[]uint32{tc.capacity, tc.capacity - 1, tc.evictChunk, tc.publishBatch},
					[]uint32{local.Size, local.Mask, local.EvictChunk, local.PublishBatch},
					"worker %d's size, mask, eviction chunk and publish batch", idx,
				)
				require.Equal(t,
					[]uint64{0, 0, 0, 0, 0, 0},
					[]uint64{local.WriteIdx, local.ReadableIdx, local.PublishedWriteIdx, local.EvictIdx, uint64(local.NextSeqno), uint64(local.BatchRecords)},
					"worker %d's private positions", idx,
				)
				require.Equal(t, layout.RingWorkerPublished{}, worker.Published, "worker %d's positions", idx)
				data := worker.Local.Data.Get()
				require.NotNil(t, data)
				require.Equal(t, make([]byte, tc.capacity), unsafe.Slice(data, tc.capacity), "worker %d's area", idx)
				areas[data] = true
			}
			require.Len(t, areas, int(tc.workers), "each worker has its own area")
		})
	}
}

// Test_Ring_Sources_ReadEachWorkersRing verifies that a ring has one
// source per worker, each loading that worker's published positions and
// copying from that worker's data area, wrapping at its end.
func Test_Ring_Sources_ReadEachWorkersRing(t *testing.T) {
	owner := newOwner(8*datasize.MB, 3)
	ring, err := ringshm.NewRing(owner, "sources", 64, ringshm.DefaultPublishBatch)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ring.Free()) })
	workers := ring.Workers()
	for idx := range workers {
		data := unsafe.Slice(workers[idx].Local.Data.Get(), 64)
		for offset := range data {
			data[offset] = byte(idx*64 + offset)
		}
		workers[idx].Published.WriteIdx = uint64(100 + idx)
		workers[idx].Published.ReadableIdx = uint64(idx)
	}

	sources, err := ring.Sources()

	require.NoError(t, err)
	require.Len(t, sources, len(workers))
	for idx, source := range sources {
		write, readable := source.Indices()
		require.Equal(t, []uint64{uint64(100 + idx), uint64(idx)}, []uint64{write, readable}, "worker %d's positions", idx)
		copied := make([]byte, 4)
		source.CopyRange(copied, 62, 4)
		require.Equal(t, []byte{byte(idx*64 + 62), byte(idx*64 + 63), byte(idx * 64), byte(idx*64 + 1)}, copied, "worker %d's area", idx)
	}
}

// Test_NewRing_AcceptsLongestName verifies that the longest name the
// object's name field holds builds a ring.
func Test_NewRing_AcceptsLongestName(t *testing.T) {
	owner := newOwner(8*datasize.MB, 1)
	name := strings.Repeat("r", ringshm.MaxNameLen-1)

	ring, err := ringshm.NewRing(owner, name, 64, ringshm.DefaultPublishBatch)

	require.NoError(t, err)
	require.Equal(t, name, shm.String(ring.Object().Name[:]))
	require.NoError(t, ring.Free())
}

// Test_NewRing_RefusesBeforeAllocating verifies that a name, a capacity,
// a publish batch or a dataplane worker count no ring can have is refused
// with its sentinel and leaves the agent as it found it.
func Test_NewRing_RefusesBeforeAllocating(t *testing.T) {
	cases := []struct {
		name         string
		ring         string
		capacity     uint32
		publishBatch uint32
		workers      uint64
		err          error
	}{
		{name: "empty name", ring: "", capacity: 64, publishBatch: 8, workers: 1, err: cpconfig.ErrInvalidName},
		{name: "name with a NUL", ring: "ring\x00tail", capacity: 64, publishBatch: 8, workers: 1, err: cpconfig.ErrInvalidName},
		{name: "name filling its field", ring: strings.Repeat("r", ringshm.MaxNameLen), capacity: 64, publishBatch: 8, workers: 1, err: cpconfig.ErrInvalidName},
		{name: "zero capacity", ring: "ring", capacity: 0, publishBatch: 8, workers: 1, err: ringshm.ErrInvalidRing},
		{name: "capacity below the frame", ring: "ring", capacity: 4, publishBatch: 8, workers: 1, err: ringshm.ErrInvalidRing},
		{name: "capacity not a power of two", ring: "ring", capacity: 12, publishBatch: 8, workers: 1, err: ringshm.ErrInvalidRing},
		{name: "larger capacity not a power of two", ring: "ring", capacity: 24, publishBatch: 8, workers: 1, err: ringshm.ErrInvalidRing},
		{name: "capacity above the largest block", ring: "ring", capacity: 2 * largestBlock, publishBatch: 8, workers: 1, err: ringshm.ErrInvalidRing},
		{name: "zero publish batch", ring: "ring", capacity: 64, publishBatch: 0, workers: 1, err: ringshm.ErrInvalidRing},
		{name: "publish batch above the maximum", ring: "ring", capacity: 64, publishBatch: ringshm.MaxPublishBatch + 1, workers: 1, err: ringshm.ErrInvalidRing},
		{name: "dataplane without workers", ring: "ring", capacity: 64, publishBatch: 8, workers: 0, err: ringshm.ErrWorkerCount},
		{name: "dataplane of more workers than a ring holds", ring: "ring", capacity: 64, publishBatch: 8, workers: 1<<16 - 1, err: ringshm.ErrWorkerCount},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner(8*datasize.MB, tc.workers)
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

			ring, err := ringshm.NewRing(owner, tc.ring, tc.capacity, tc.publishBatch)

			require.ErrorIs(t, err, tc.err)
			require.Nil(t, ring)
			requireAgentAsFound(t, owner, free)
		})
	}
}

// Test_NewRing_ExhaustionFreesEverything verifies that a build that runs
// out of memory at any of its allocations, the object, the metadata or a
// worker's data area, gives the agent back every byte it took.
func Test_NewRing_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner(8*datasize.MB, 2)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	failed := nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		ring, err := ringshm.NewRing(owner, "ring", 4096, ringshm.DefaultPublishBatch)
		if err != nil {
			return err
		}
		return ring.Free()
	})

	require.Equal(t, 4, failed, "the object, the metadata and two data areas")
	requireAgentAsFound(t, owner, free)
}

// Test_Ring_Free_LeavesHandleInert verifies that a freed ring gives the
// agent back every byte, reads as empty, opens no source or reader and is
// not freed again.
func Test_Ring_Free_LeavesHandleInert(t *testing.T) {
	owner := newOwner(8*datasize.MB, 2)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	ring, err := ringshm.NewRing(owner, "freed", 64, ringshm.DefaultPublishBatch)
	require.NoError(t, err)

	require.NoError(t, ring.Free())
	require.NoError(t, ring.Free(), "a freed ring is not freed again")

	requireAgentAsFound(t, owner, free)
	require.Nil(t, ring.Object())
	require.Zero(t, ring.Capacity())
	require.Zero(t, ring.PublishBatch())
	require.Empty(t, ring.Workers())
	_, err = ring.Sources()
	require.Error(t, err, "a freed ring has no sources")
	_, err = ring.OpenReaders()
	require.Error(t, err, "a freed ring opens no readers")
}

// Test_Constants_MatchRingpb verifies that the limits the request
// validation checks on its own are those of the ring object.
func Test_Constants_MatchRingpb(t *testing.T) {
	require.Equal(t, ringpb.MaxRingNameLen, ringshm.MaxNameLen)
	require.Equal(t, uint64(ringpb.MinRingCapacity), layout.RingRecordFrameSize)
	require.Equal(t, uint32(ringpb.DefaultPublishBatch), ringshm.DefaultPublishBatch)
	require.Equal(t, uint32(ringpb.MaxPublishBatch), ringshm.MaxPublishBatch)
}
