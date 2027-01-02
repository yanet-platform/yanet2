//go:build linux && (amd64 || arm64)

package l3bshm_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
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
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_CanDoubleSessionTable_Overflow verifies that the largest overflow
// chunk fits exactly and the next doubling is skipped despite a higher ceiling.
func Test_CanDoubleSessionTable_Overflow(t *testing.T) {
	const largest = statemap.MaxExtraBucketCount * 16
	require.True(t, l3bshm.CanDoubleSessionTable(largest/2, largest, false))
	require.False(t, l3bshm.CanDoubleSessionTable(largest, 2*largest, false))
	require.True(t, l3bshm.CanDoubleSessionTable(1<<19, 1<<21, true))
	require.False(t, l3bshm.CanDoubleSessionTable(1<<20, 1<<21, true))
	require.True(t, l3bshm.CanDoubleSessionTable(1<<20, 1<<21, false))
}

// ownerMemory keeps the relative-pointer targets within one backing block.
type ownerMemory struct {
	Dp      layout.DpConfig
	Objects [1]layout.DpObject
	Agent   layout.Agent
}

// newOwner returns an arena whose registry knows the legacy session-table type.
func newOwner() *agent.Agent {
	backing := make([]byte, (16 * datasize.MB).Bytes())
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Objects[0].Name[:], "l3b_session_table")
	memory.Dp.ObjectCount = 1
	memory.Dp.DpObjects.Set(&memory.Objects[0])
	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// ownerState captures live allocations and holds, not cumulative counters.
type ownerState struct {
	Free   uintptr
	Bytes  uint64
	Blocks uint64
	Child  *layout.MemoryContext
	Loaded uint64
}

// snapshotOwner captures the state a failed build or successful free restores.
func snapshotOwner(owner *agent.Agent) ownerState {
	context := &owner.Agent.MemoryContext
	return ownerState{
		Free:   shmalloc.FreeSize(&owner.Agent.BlockAllocator),
		Bytes:  context.BallocSize - context.BfreeSize,
		Blocks: context.BallocCount - context.BfreeCount,
		Child:  context.FirstChild.Get(),
		Loaded: owner.Agent.LoadedEntityCount,
	}
}

// Test_NewSessionTable_Geometry verifies that each zero size independently selects
// the legacy default and that both workers receive distinct zeroed counters.
func Test_NewSessionTable_Geometry(t *testing.T) {
	cases := []struct {
		name                 string
		index, extra         uint32
		wantIndex, wantExtra uint32
	}{
		{name: "both defaults", wantIndex: uint32(layout.L3sIndexSize), wantExtra: uint32(layout.L3sExtraBuckets)},
		{name: "default index", extra: 4, wantIndex: uint32(layout.L3sIndexSize), wantExtra: 4},
		{name: "default extra buckets", index: 16, wantIndex: 16, wantExtra: uint32(layout.L3sExtraBuckets)},
		{name: "explicit geometry", index: 16, extra: 4, wantIndex: 16, wantExtra: 4},
		{name: "rounded geometry", index: 17, extra: 3, wantIndex: 32, wantExtra: 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner()
			before := snapshotOwner(owner)
			table, err := l3bshm.NewSessionTable(owner, "sessions", 2, tc.index, tc.extra)
			require.NoError(t, err)
			object := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
			require.Equal(t, "l3b_session_table", shm.String(object.CpObject.Type[:]))
			require.Equal(t, "sessions", shm.String(object.CpObject.Name[:]))
			require.Zero(t, uintptr(unsafe.Pointer(object))%uintptr(layout.L3bSessionTableObjectAlign))
			layer := object.Table.Head.Get()
			require.NotNil(t, layer)
			require.True(t, layer.Next.IsNil())
			require.True(t, object.Table.Stale.IsNil())
			require.Equal(t, tc.wantIndex, layer.IndexSize)
			require.Equal(t, tc.wantExtra, layer.ExtraSize)
			require.Equal(t, uint16(2), layer.WorkerCount)
			require.Equal(t, uint16(unsafe.Sizeof(layout.L3sKey{})), layer.KeySize)
			require.Equal(t, uint16(unsafe.Sizeof(layout.L3sValue{})), layer.ValueSize)
			require.Equal(t, uint8(layout.FwmapHashFnv1a), layer.HashFnId)
			require.Equal(t, uint8(layout.FwmapKeyEqualDefault), layer.KeyEqualFnId)
			require.Equal(t, uint8(layout.FwmapCopyKeyDefault), layer.CopyKeyFnId)
			require.Equal(t, uint8(layout.FwmapUpdateValueDefault), layer.UpdateValueFnId)
			require.Equal(t, uint8(layout.FwmapPromoteValueKeepOld), layer.PromoteValueFnId)
			require.Zero(t, uintptr(unsafe.Pointer(layer))%uintptr(layout.FwmapAlign))
			require.Zero(t, uintptr(unsafe.Pointer(layer.Buckets.Get().Get()))%uintptr(layout.FwmapBucketAlign))
			require.Zero(t, uintptr(unsafe.Pointer(layer.KeyStore.Get().Get()))%uintptr(layout.L3sKeyAlign))
			require.Zero(t, uintptr(unsafe.Pointer(layer.ValueStore.Get().Get()))%uintptr(layout.L3sValueAlign))
			counters := layer.Counters(2)
			for idx := range counters {
				require.Equal(t, layout.FwmapCounter{}, counters[idx])
				require.Zero(t, uintptr(unsafe.Pointer(&counters[idx]))%uintptr(layout.FwmapCounterAlign))
			}
			counters[0].MaxDeadline = 19
			require.Zero(t, counters[1].MaxDeadline)
			context := &object.CpObject.Entity.MemoryContext
			require.Equal(t, uint16(2), object.WorkerCount)
			require.Equal(t, []uint64{0, 0}, unsafe.Slice(object.WorkerCursors.Get(), object.WorkerCount))
			require.Equal(t, statemap.LayerStats(layer).MemoryUsed+16, context.BallocSize-context.BfreeSize)
			require.Equal(t, uint64(unsafe.Sizeof(*object)), snapshotOwner(owner).Bytes-before.Bytes)
			require.NoError(t, table.Free())
			require.Nil(t, table.Object())
			require.Equal(t, before, snapshotOwner(owner))
			require.NoError(t, table.Free())
			require.Equal(t, before, snapshotOwner(owner))
		})
	}
}

// Test_NewSessionTable_InvalidConfig verifies that validation refuses before any
// allocation, while unknown-type refusal returns the allocated header.
func Test_NewSessionTable_InvalidConfig(t *testing.T) {
	cases := []struct {
		name, objectName string
		workers          uint16
		index, extra     uint32
		unknownType      bool
		wantError        error
	}{
		{name: "nul name", objectName: "bad\x00name", workers: 2, index: 16, extra: 4, wantError: cpconfig.ErrInvalidName},
		{name: "overlong name", objectName: strings.Repeat("x", 80), workers: 2, index: 16, extra: 4, wantError: cpconfig.ErrInvalidName},
		{name: "no workers", objectName: "sessions", index: 16, extra: 4, wantError: statemap.ErrInvalidConfig},
		{name: "index overflow", objectName: "sessions", workers: 2, index: 1<<30 + 1, extra: 4, wantError: statemap.ErrInvalidConfig},
		{name: "extra overflow", objectName: "sessions", workers: 2, index: 16, extra: 1<<20 + 1, wantError: statemap.ErrInvalidConfig},
		{name: "unknown type", objectName: "sessions", workers: 2, index: 16, extra: 4, unknownType: true, wantError: cpconfig.ErrUnknownType},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner()
			if tc.unknownType {
				owner.Instance.Dp.ObjectCount = 0
			}
			before := snapshotOwner(owner)
			allocations := owner.Agent.MemoryContext.BallocCount
			table, err := l3bshm.NewSessionTable(owner, tc.objectName, tc.workers, tc.index, tc.extra)
			require.ErrorIs(t, err, tc.wantError)
			require.Nil(t, table)
			if !tc.unknownType {
				require.Equal(t, allocations, owner.Agent.MemoryContext.BallocCount)
			}
			require.Equal(t, before, snapshotOwner(owner))
		})
	}
}

// Test_NewSessionTable_SecureSeeds verifies that a fresh process does not use a
// fixed seed or the known deterministic sequence; it does not certify entropy.
func Test_NewSessionTable_SecureSeeds(t *testing.T) {
	const seedEnvironment = "YANET_L3B_TABLE_SEEDS"
	if os.Getenv(seedEnvironment) == "1" {
		owner := newOwner()
		var seeds []uint32
		for range 4 {
			table, err := l3bshm.NewSessionTable(owner, "sessions", 2, 16, 4)
			require.NoError(t, err)
			object := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
			seeds = append(seeds, object.Table.Head.Get().HashSeed)
			require.NoError(t, table.Free())
		}
		require.NoError(t, json.NewEncoder(os.Stdout).Encode(seeds))
		return
	}
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^Test_NewSessionTable_SecureSeeds$", "-test.count=1")
	command.Env = append(os.Environ(), seedEnvironment+"=1")
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	var seeds []uint32
	require.NoError(t, json.NewDecoder(bytes.NewReader(output)).Decode(&seeds))
	require.Len(t, seeds, 4)
	unique := map[uint32]struct{}{}
	var predictable []uint32
	state := uint64(1)
	for _, seed := range seeds {
		unique[seed] = struct{}{}
		state = state*1103515245 + 12345
		predictable = append(predictable, uint32(state))
	}
	require.Greater(t, len(unique), 1)
	require.NotEqual(t, predictable, seeds)
}

// Test_NewSessionTable_EachAllocationFailure verifies that every failed prefix
// restores live memory contexts and holds, not just the final successful build.
func Test_NewSessionTable_EachAllocationFailure(t *testing.T) {
	owner := newOwner()
	before := snapshotOwner(owner)
	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		expected := before
		expected.Free = shmalloc.FreeSize(&owner.Agent.BlockAllocator)
		table, err := l3bshm.NewSessionTable(owner, "sessions", 2, 16, 4)
		if err != nil {
			require.Nil(t, table)
		} else {
			err = table.Free()
		}
		require.Equal(t, expected, snapshotOwner(owner))
		return err
	})
	require.Equal(t, before, snapshotOwner(owner))
}

// Test_SessionTable_FreeBothChains verifies that multiple active layers and a
// parked stale layer are all reclaimed by a single successful destruction.
func Test_SessionTable_FreeBothChains(t *testing.T) {
	owner := newOwner()
	before := snapshotOwner(owner)
	table, err := l3bshm.NewSessionTable(owner, "sessions", 2, 16, 4)
	require.NoError(t, err)
	object := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
	oldest := object.Table.Head.Get()
	for idx := range oldest.Counters(2) {
		oldest.Counters(2)[idx].MaxDeadline = 10
	}
	config := statemap.Config{KeySize: uint16(unsafe.Sizeof(layout.L3sKey{})), ValueSize: uint16(unsafe.Sizeof(layout.L3sValue{})), WorkerCount: 2, IndexSize: 16, ExtraBucketCount: 4, HashSeed: 1}
	for range 2 {
		require.NoError(t, statemap.InsertLayer(&object.Table, &object.CpObject.Entity.MemoryContext, config))
		for idx := range object.Table.Head.Get().Counters(2) {
			object.Table.Head.Get().Counters(2)[idx].MaxDeadline = 30
		}
	}
	statemap.UnlinkStale(&object.Table, 15)
	require.Equal(t, uint32(2), statemap.LayerCount(object.Table.Head.Get()))
	require.Equal(t, uint32(1), statemap.StaleCount(&object.Table))
	require.NoError(t, table.Free())
	require.Equal(t, before, snapshotOwner(owner))
}

// Test_SessionTable_FreeReferenced verifies that publication and a pinned retired
// generation each prevent destruction until their last reference is released.
func Test_SessionTable_FreeReferenced(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Workers: 2, CPMemory: uint64(128 * datasize.MB), ObjectTypes: []string{"l3b_session_table"}})
	owner, err := agent.Attach(dataplane.Instance(), "l3b", uint64(16*datasize.MB))
	require.NoError(t, err)
	before := snapshotOwner(owner)
	table, err := l3bshm.NewSessionTable(owner, "sessions", 2, 16, 4)
	require.NoError(t, err)
	object := table.Object()
	require.NoError(t, cpconfig.UpdateObjects(dataplane.Instance(), []*layout.CpObject{object}, cpconfig.WithDelivery(dataplane.Deliver)))
	held := snapshotOwner(owner)
	require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced)
	require.Same(t, object, table.Object())
	require.Equal(t, held, snapshotOwner(owner))
	pin, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	require.NoError(t, cpconfig.DeleteObject(dataplane.Instance(), "l3b_session_table", "sessions", cpconfig.WithDelivery(dataplane.Deliver)))
	require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced)
	require.Same(t, object, table.Object())
	pin.Release()
	require.NoError(t, table.Free())
	require.Nil(t, table.Object())
	require.Equal(t, before, snapshotOwner(owner))
	require.NoError(t, table.Free())
	require.Equal(t, before, snapshotOwner(owner))
}
