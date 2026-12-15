//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_WLCTableIdentity verifies that a bad table binding is
// rejected before a worker can sample a different virtual service.
func Test_ModulePublisher_WLCTableIdentity(t *testing.T) {
	checkWLCTables(t, 1, pb.Scheduler_SCHEDULER_HASH)
}

// Test_ModulePublisher_WLCSharedWorkers verifies that two services share the
// worker notifications without mixing their samples or losing either request.
func Test_ModulePublisher_WLCSharedWorkers(t *testing.T) {
	checkWLCTables(t, 2, pb.Scheduler_SCHEDULER_WLC)
}

// checkWLCTables creates two services with one and three live sessions.
func checkWLCTables(t *testing.T, workers int, neighbor pb.Scheduler) {
	t.Helper()
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, workers)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	names := []string{"target", "neighbor"}
	var assignments []l3b.HealthAssignment
	for _, name := range names {
		assignments = append(assignments, l3b.HealthAssignment{
			ID: name, VS: name, Username: "checker", Revision: "revision",
			ClockDomain: domain, LeaseMs: 30000,
			Checks: []l3b.HealthCheck{{Address: "192.0.2.1", ID: "probe", Retries: new(uint8(0)), MaxAgeMs: 30000}},
		})
	}
	publisher, err := l3b.NewHealthPublisher(owner, assignments, delivery)
	require.NoError(t, err)
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	checker := l3b.ResolvedIdentity{Username: "checker", AuthMethod: l3b.AuthMethodX509}
	var bindings []*pb.ObjectRef
	for idx, name := range names {
		scheduler := neighbor
		if idx == 0 {
			scheduler = pb.Scheduler_SCHEDULER_WLC
		}
		service := &pb.VirtualService{
			Name:            name,
			Parent:          &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation},
			Key:             &pb.VsKey{Vip: []byte{192, 0, 2, byte(20 + idx)}, Protocol: pb.Transport_TRANSPORT_UDP.Enum(), Port: new(uint32(80))},
			Scheduler:       scheduler.Enum(),
			MaxSessionSlots: new(uint32(1024)),
			SourceBaseIpv4:  []byte{192, 0, 2, 30},
			Reals:           &pb.RealList{Members: []*pb.Real{{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}}}},
		}
		created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
			Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, name), InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		ref := &pb.ObjectRef{Name: name, Incarnation: created.Accepted.Incarnation}
		bindings = append(bindings, ref)
		initial, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name})
		require.NoError(t, err)
		require.Len(t, initial.Page.Reals, 1)
		real := initial.Page.Reals[0].Real
		_, err = publisher.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: name, ExpectedToken: created.Accepted.Token, Targets: []*pb.SetState{{Real: real, Enabled: new(true)}},
		})
		require.NoError(t, err)
		open := &pb.OpenHealthStreamRequest{AssignmentId: []byte(name), ActivationId: initial.Page.VsState.HealthActivationId}
		stream, err := publisher.OpenHealthStream(ctx, checker, open)
		require.NoError(t, err)
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		_, err = publisher.SubmitHealthView(ctx, checker, &pb.SubmitHealthViewRequest{
			Context: &pb.HealthContext{AssignmentId: open.AssignmentId, ActivationId: open.ActivationId, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte("revision")},
			Checks:  []*pb.CheckerEvidence{{Vs: ref, Real: real, CheckerId: []byte("probe"), ProbeId: []byte("first"), Success: new(true), ProbeStartedMs: now, ProbeCompletedMs: now}},
		})
		require.NoError(t, err)
	}
	_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{Members: bindings}},
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	for idx, count := range []int{1, 3} {
		for port := range count {
			frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", fmt.Sprintf("192.0.2.%d", 20+idx), uint16(12000+port), 80)
			result, err := dataplane.Round(idx%workers, 0, frame)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
		}
	}
	checkLoads := func() {
		t.Helper()
		for idx, name := range names {
			list, err := publisher.ListSessions(ctx, &pb.ListSessionsRequest{Name: name})
			require.NoError(t, err)
			require.Len(t, list.GetPage().GetRecords(), []int{1, 3}[idx])
		}
	}
	checkLoads()
	sample := func() error {
		t.Helper()
		request, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		finished := make(chan error, 1)
		go func() { finished <- publisher.RecomputeWLC(request) }()
		poll := time.NewTicker(time.Millisecond)
		defer poll.Stop()
		for {
			select {
			case err := <-finished:
				require.NoError(t, request.Err())
				return err
			case <-poll.C:
				for worker := range workers {
					_, err := dataplane.Round(worker, 0)
					require.NoError(t, err)
				}
			}
		}
	}
	// Establish adaptive weights before testing an equal-weight confirmation.
	require.NoError(t, sample())
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	key := func(name string) string { return fmt.Sprintf("vs-%x", sha256.Sum256([]byte(name))) }
	if neighbor == pb.Scheduler_SCHEDULER_WLC {
		roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
		require.Len(t, roots, workers)
		request, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		finished := make(chan error, 1)
		go func() { finished <- publisher.RecomputeWLC(request) }()
		var previous uint64
		for _, name := range []string{"neighbor", "target"} {
			object := generation.LookupObject(objectshm.VirtualServiceObjectType, key(name))
			require.NotNil(t, object)
			record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
			slots := unsafe.Slice(record.Samples.Get(), record.SampleCount)
			require.Len(t, slots, workers)
			require.Eventually(t, func() bool {
				return atomic.LoadUint64(&roots[1].Get().PendingObject) != 0
			}, 500*time.Millisecond, time.Millisecond)
			ticket := atomic.LoadUint64(&slots[0].Ticket)
			require.Greater(t, ticket, previous)
			require.Zero(t, ticket&3)
			previous = ticket
			var total uint64
			for idx := range roots {
				root := roots[idx].Get()
				pending := atomic.LoadUint64(&root.PendingObject)
				require.Positive(t, pending)
				require.LessOrEqual(t, pending, root.ObjectCount)
				objects := unsafe.Slice(root.Objects.Get(), root.ObjectCount)
				require.Same(t, object, objects[pending-1].Get().CpObject.Get())
				require.Equal(t, ticket, atomic.LoadUint64(&slots[idx].Ticket))
				if idx == 1 {
					require.ErrorContains(t, publisher.RecomputeWLC(request), "incomplete WLC observation")
					require.Equal(t, pending, atomic.LoadUint64(&root.PendingObject))
				}
				_, err := dataplane.Round(idx, 0)
				require.NoError(t, err)
				require.Equal(t, ticket+2, atomic.LoadUint64(&slots[idx].Ticket))
				require.EqualValues(t, 1, slots[idx].Valid)
				total += *slots[idx].Counts.Get()
			}
			require.Equal(t, map[string]uint64{"neighbor": 3, "target": 1}[name], total)
			t.Logf("service=%s serial=%d sessions=%d", name, ticket>>2, total)
		}
		require.NoError(t, <-finished)
		require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
		for _, name := range names {
			status, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name})
			require.NoError(t, err)
			require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, status.Page.VsState.Wlc.Freshness)
			require.NotEmpty(t, status.Page.VsState.Wlc.ConfirmationId)
		}
		checkLoads()
		// With no eligible servers, only the second sample can confirm an
		// active empty result. The first must replace the fallback.
		readTarget := func() *pb.VsStatusPage {
			t.Helper()
			response, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: names[0]})
			require.NoError(t, err)
			return response.Page
		}
		active := readTarget()
		_, err = publisher.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: names[0], ExpectedToken: active.AcceptedToken,
			Targets: []*pb.SetState{{Real: active.Reals[0].Real, Enabled: new(false)}},
		})
		require.NoError(t, err)
		fallback := readTarget().VsState
		require.False(t, fallback.Wlc.GetApplicable())
		require.NoError(t, sample())
		empty := readTarget().VsState
		require.NotEqual(t, fallback.Publication, empty.Publication)
		require.True(t, empty.Wlc.GetApplicable())
		require.Empty(t, empty.Wlc.ConfirmationId)
		require.NoError(t, sample())
		confirmed := readTarget().VsState
		require.Equal(t, empty.Publication, confirmed.Publication)
		require.NotEmpty(t, empty.Wlc.InputPublication)
		require.Equal(t, empty.Publication, empty.Wlc.ResultPublication)
		require.Equal(t, empty.Wlc.InputPublication, confirmed.Wlc.InputPublication)
		require.Equal(t, empty.Wlc.ResultPublication, confirmed.Wlc.ResultPublication)
		require.NotEqual(t, empty.Wlc.SampleId, confirmed.Wlc.SampleId)
		require.NotEmpty(t, confirmed.Wlc.ConfirmationId)
		return
	}
	table := func(name string) *layout.L3bSessionTableObject {
		t.Helper()
		object := generation.LookupObject(objectshm.SessionTableObjectType, key(name))
		require.NotNil(t, object)
		return (*layout.L3bSessionTableObject)(unsafe.Pointer(object))
	}
	own, other := table(names[0]), table(names[1])
	require.NotSame(t, own, other)
	require.Equal(t, own.Table.Head.Load().IndexSize, other.Table.Head.Load().IndexSize)
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(objectshm.VirtualServiceObjectType, key(names[0]))))
	require.NotNil(t, record)
	require.Same(t, own, record.VirtualService.SessionTable.Get())
	require.EqualValues(t, 1, record.SampleCount)
	slot := record.Samples.Get()
	require.NotNil(t, slot)
	seen := func() int {
		count := 0
		for _, entry := range unsafe.Slice(slot.Seen.Get(), slot.Capacity) {
			if entry.Family != 0 {
				count++
			}
		}
		return count
	}
	require.NoError(t, sample())
	require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
	before := atomic.LoadUint64(&slot.Ticket)
	require.EqualValues(t, 2, before&3)
	require.EqualValues(t, 1, slot.Valid)
	require.Equal(t, 1, seen())
	func() {
		defer record.VirtualService.SessionTable.Set(own)
		record.VirtualService.SessionTable.Set(other)
		_, err := publisher.ListSessions(ctx, &pb.ListSessionsRequest{Name: names[0]})
		require.Equal(t, codes.Unavailable, status.Code(err))
		err = sample()
		after := atomic.LoadUint64(&slot.Ticket)
		t.Logf("ticket %d -> %d, valid=%d, visited=%d, error=%v", before, after, slot.Valid, seen(), err)
		assert.Error(t, err)
		assert.Equal(t, before, after, "worker request issued despite mismatched table")
		assert.Equal(t, 1, seen(), "worker scanned the neighbor's three keys")
	}()
	require.Same(t, own, record.VirtualService.SessionTable.Get())
	require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
	checkLoads()
	require.NoError(t, sample())
	require.Greater(t, atomic.LoadUint64(&slot.Ticket), before)
	require.EqualValues(t, 1, slot.Valid)
	require.Equal(t, 1, seen())
}
