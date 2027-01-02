//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// prependSessionFront reproduces the shared table change without publishing a VS.
func prependSessionFront(t *testing.T, table *layout.L3bSessionTableObject) *layout.Fwmap {
	t.Helper()
	back := table.Table.Head.Load()
	require.Nil(t, back.Next.Load())
	require.NoError(t, statemap.InsertLayer(&table.Table, &table.CpObject.Entity.MemoryContext, statemap.Config{
		KeySize:              back.KeySize,
		ValueSize:            back.ValueSize,
		WorkerCount:          back.WorkerCount,
		IndexSize:            128,
		HashSeed:             back.HashSeed ^ 1 | 2,
		ExtraBucketCount:     8,
		PromoteValueFunction: layout.FwmapPromoteValueKeepOld,
	}))
	front := table.Table.Head.Load()
	require.Same(t, back, front.Next.Load())
	return front
}

// Test_L3B_SuppressedBackAfterReuse verifies that replacing an expired front
// slot with another key cannot bring the still-live back pin back into use.
func Test_L3B_SuppressedBackAfterReuse(t *testing.T) {
	config := sessionConfig()
	dataplane, service, table := sessionPipeline(t, config, layers.IPProtocolUDP)
	reader, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer reader.Release()
	positions := reader.NamedModulePositions("l3b", "test")
	require.Len(t, positions, 1)
	frame := func(client string) []byte {
		return nativeFrame(t, false, layers.IPProtocolUDP, client, "192.0.2.20", 12345, 80)
	}
	forward := func(packet []byte, now uint64, real byte) {
		t.Helper()
		setWorkerMillis(t, dataplane, now)
		result, err := dataplane.TimedSegmentedRound(0, 0, []uint64{}, nil, [][]byte{packet})
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		require.Equal(t, []byte{192, 0, 2, real}, result.Output[0][30:34])
	}
	first := frame("10.0.0.1")
	forward(first, 1000, 1)
	back := table.Table.Head.Load()
	key, original, err := objectshm.ReadSlot(back, 0)
	require.NoError(t, err)
	require.EqualValues(t, 61000, original.ExpiresAt)
	front := prependSessionFront(t, table)
	require.NoError(t, service.UpdateRing([]uint32{1}))
	// Exhaust the second lock after the front has already been acquired.
	require.Zero(t, back.IndexMask>>back.BucketsChunkShift)
	buckets := unsafe.Slice(back.Buckets.Get().Get(), back.IndexMask+1)
	var lock *int32
	for idx := range buckets {
		for _, deadline := range buckets[idx].Deadline {
			if deadline != 0 {
				require.Nil(t, lock)
				lock = &buckets[idx].Lock.Cnt
			}
		}
	}
	require.NotNil(t, lock)
	func() {
		const writer int32 = 2
		require.True(t, atomic.CompareAndSwapInt32(lock, 0, writer))
		defer func() { require.Equal(t, writer, atomic.SwapInt32(lock, 0)) }()
		result, err := dataplane.Round(0, 0, first)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Equal(t, [][]byte{first}, result.Drop)
	}()
	dataplane.RequireModuleCounter(t, positions[0], "session_read", 1, uint64(len(first)))
	require.Zero(t, front.KeyCursor)
	require.Zero(t, statemap.MaxDeadline(front))
	require.EqualValues(t, 1, *table.WorkerCursors.Get())
	_, unchanged, err := objectshm.ReadSlot(back, 0)
	require.NoError(t, err)
	require.Equal(t, original, unchanged)

	// Only the next write has zero lifetime. Its successful copy still wins.
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object()))
	record.VirtualService.SessionTimeouts.Udp = 0
	forward(first, 1010, 1)
	record.VirtualService.SessionTimeouts.Udp = 60000
	firstKey, copied, err := objectshm.ReadSlot(front, 0)
	require.NoError(t, err)
	require.Equal(t, key, firstKey)
	require.EqualValues(t, 1010, copied.ExpiresAt)
	require.Equal(t, original.Incarnation, copied.Incarnation)
	require.EqualValues(t, 1, *table.WorkerCursors.Get())
	// Flipping bit seven keeps the low seven FNV bits for every seed.
	require.Less(t, front.IndexMask, uint32(128))
	forward(frame("10.0.0.129"), 1011, 2)
	otherKey, reused, err := objectshm.ReadSlot(front, 0)
	require.NoError(t, err)
	require.NotEqual(t, key, otherKey)
	require.Equal(t, copied.Sequence+2, reused.Sequence)
	require.EqualValues(t, 1, front.KeyCursor)
	forward(first, 1012, 2)
	require.EqualValues(t, 3, *table.WorkerCursors.Get())
	require.EqualValues(t, 2, front.KeyCursor)
	returnedKey, returned, err := objectshm.ReadSlot(front, 1)
	require.NoError(t, err)
	require.Equal(t, key, returnedKey)
	require.Equal(t, config.RealServers[1].Incarnation, returned.Incarnation)
	require.EqualValues(t, 61012, returned.ExpiresAt)
	backKey, suppressed, err := objectshm.ReadSlot(back, 0)
	require.NoError(t, err)
	require.Equal(t, key, backKey)
	original.Suppressed = 1
	require.Equal(t, original, suppressed)
	require.Equal(t, original.ExpiresAt, statemap.MaxDeadline(back))
	dataplane.RequireModuleCounter(t, positions[0], "drop", 1, uint64(len(first)))
}

// Test_ModulePublisher_InterruptedGrowth models the observable head/export
// mismatch, independently of process death and abandoned publication locks.
func Test_ModulePublisher_InterruptedGrowth(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	attach := func() *l3b.ModulePublisher {
		t.Helper()
		owner, err := agent.Attach(instance, "l3b", 16<<20)
		require.NoError(t, err)
		return l3b.NewModulePublisher(owner, delivery)
	}
	previous := attach()
	const name = "interrupted"
	permit := func(kind pb.Kind) []byte {
		t.Helper()
		grant, err := previous.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := previous.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: permit(pb.KindService)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Name = name
	service.Parent = &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation}
	service.MaxSessionSlots = new(uint32(1024))
	created, err := previous.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
		Vs:                  service,
		Permit:              permit(pb.KindVirtualService),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	reader, err := instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	var table *layout.L3bSessionTableObject
	for _, entry := range reader.Objects() {
		if entry.Type == objectshm.SessionTableObjectType {
			table = (*layout.L3bSessionTableObject)(unsafe.Pointer(reader.LookupObject(entry.Type, entry.Name)))
		}
	}
	require.NotNil(t, table)
	old := table.Table.Head.Load()
	require.EqualValues(t, 64, old.IndexSize)
	front := prependSessionFront(t, table)
	current := attach()
	page, err := current.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: name})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, page)
	_, err = current.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequestT{
		Name:          name,
		ExpectedToken: created.Accepted.Token,
		NewSlots:      new(uint32(128)),
	})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Same(t, reader.Gen, instance.Cp.CpConfigGen.Load())
	require.Same(t, front, table.Table.Head.Load())
	require.Same(t, old, front.Next.Load())
	require.Zero(t, front.KeyCursor)
}
