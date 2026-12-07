//go:build linux && (amd64 || arm64)

package fwstatemaptest_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm/fwstatemaptest"
)

// ownerMemory is a test agent's memory before its arena: a dataplane zone
// header whose object table names every map type, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Objects [3]layout.DpObject
	Agent   layout.Agent
}

// newOwner returns an agent over a 4 MiB arena serving a dataplane that
// knows every map type, all in one block of Go memory.
func newOwner() *agent.Agent {
	backing := make([]byte, 4<<20)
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

// Test_AppendLocalEvents_PreservesRejectedBatches verifies that a batch
// for a worker without a slot, with a frame of the wrong size or family,
// or over the slot's room is refused without touching the slot, and that
// a new round drops the records of the earlier one.
func Test_AppendLocalEvents_PreservesRejectedBatches(t *testing.T) {
	cases := []struct {
		name        string
		kind        fwstatemapshm.Kind
		family      byte
		otherFamily byte
	}{
		{
			name: "IPv4 worker stash", kind: fwstatemapshm.KindV4,
			family: byte(layout.FwStateAddrTypeIp4), otherFamily: byte(layout.FwStateAddrTypeIp6),
		},
		{
			name: "IPv6 worker stash", kind: fwstatemapshm.KindV6,
			family: byte(layout.FwStateAddrTypeIp6), otherFamily: byte(layout.FwStateAddrTypeIp4),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fwMap, err := fwstatemapshm.NewMap(newOwner(), "events", tc.kind, fwstatemapshm.Config{
				IndexSize: 16, WorkerCount: 2, StashSize: uint64(2 * fwstatemapshm.StashRecordSize),
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, fwMap.Free()) })
			const familyOffset = unsafe.Offsetof(layout.FwStateSyncFrame{}.AddrType)
			frame := make([]byte, fwstatemapshm.SyncFrameSize)
			frame[familyOffset] = tc.family
			wrongFamily := append([]byte(nil), frame...)
			wrongFamily[familyOffset] = tc.otherFamily

			require.ErrorIs(t, fwstatemaptest.AppendLocalEvents(fwMap, 2, 1, frame), fwstatemaptest.ErrRefused)
			require.ErrorIs(t, fwstatemaptest.AppendLocalEvents(fwMap, 0, 1, frame, frame[:10]), fwstatemaptest.ErrRefused)
			require.ErrorIs(t, fwstatemaptest.AppendLocalEvents(fwMap, 0, 1, frame, wrongFamily), fwstatemaptest.ErrRefused)
			require.ErrorIs(t, fwstatemaptest.AppendLocalEvents(fwMap, 0, 1, frame, frame, frame), fwstatemaptest.ErrRefused)
			require.Empty(t, records(t, fwMap, 0))

			require.NoError(t, fwstatemaptest.AppendLocalEvents(fwMap, 0, 1, frame))
			require.ErrorIs(t, fwstatemaptest.AppendLocalEvents(fwMap, 0, 1, frame, frame), fwstatemaptest.ErrRefused)
			first := records(t, fwMap, 0)
			require.Equal(t, []fwstatemapshm.StashRecord{{Frame: frame, Status: fwstatemapshm.StashRecordPending}}, first)
			require.Empty(t, records(t, fwMap, 1))

			require.ErrorIs(t, fwstatemaptest.AppendLocalEvents(fwMap, 0, 2, wrongFamily), fwstatemaptest.ErrRefused)
			require.Equal(t, first, records(t, fwMap, 0), "a refused batch keeps the earlier round")
			require.NoError(t, fwstatemaptest.AppendLocalEvents(fwMap, 0, 2, frame, frame))
			require.Len(t, records(t, fwMap, 0), 2)
		})
	}
}

// records returns the records of a worker's stash.
func records(t *testing.T, fwMap *fwstatemapshm.Map, worker uint16) []fwstatemapshm.StashRecord {
	t.Helper()
	got, err := fwMap.StashRecords(worker)
	require.NoError(t, err)
	return got
}

// Test_AppendLocalEvents_RefusesANAT64Map verifies that an append to a
// nat64 map's stash is refused before it touches a slot.
func Test_AppendLocalEvents_RefusesANAT64Map(t *testing.T) {
	fwMap, err := fwstatemapshm.NewMap(newOwner(), "sessions", fwstatemapshm.KindNAT64, fwstatemapshm.Config{
		IndexSize: 16, ExtraBucketCount: 4, WorkerCount: 1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fwMap.Free()) })

	// A frame of the family a nat64 map would pass for: only its kind
	// refuses it.
	const familyOffset = unsafe.Offsetof(layout.FwStateSyncFrame{}.AddrType)
	frame := make([]byte, fwstatemapshm.SyncFrameSize)
	frame[familyOffset] = byte(layout.FwStateAddrTypeIp4)
	require.ErrorIs(
		t,
		fwstatemaptest.AppendLocalEvents(fwMap, 0, 1, frame),
		fwstatemapshm.ErrNoFirewallState,
	)

	slot := &unsafe.Slice(fwMap.Stash().Slots.Get(), 1)[0]
	require.Zero(t, slot.Iteration, "the round is not marked")
	require.Zero(t, slot.Count, "no record is counted")
}

// Test_LookupState_RefusesANAT64Map verifies that a lookup in a nat64 map
// is refused by its kind and not by the size of the key: the key here is
// of the IPv6 address size, which the map would refuse under another
// error were the refusal of the kind gone.
func Test_LookupState_RefusesANAT64Map(t *testing.T) {
	fwMap, err := fwstatemapshm.NewMap(newOwner(), "sessions", fwstatemapshm.KindNAT64, fwstatemapshm.Config{
		IndexSize: 16, ExtraBucketCount: 4, WorkerCount: 1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fwMap.Free()) })

	_, err = fwstatemaptest.LookupState(fwMap, fwstatemapshm.StateKey{
		SrcAddr: make([]byte, 16),
		DstAddr: make([]byte, 16),
	})
	require.ErrorIs(t, err, fwstatemapshm.ErrNoFirewallState)
}
