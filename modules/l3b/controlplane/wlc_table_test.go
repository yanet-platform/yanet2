//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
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

type sampleRejection func()

func (m sampleRejection) Error() string {
	m()
	return "reject sample"
}

// checkWLCTables creates two services with one and three live sessions.
func checkWLCTables(t *testing.T, workers int, neighbor pb.Scheduler) {
	t.Helper()
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, workers)
	owner := dataplane.AttachAgent(t, "l3b", 16<<20)
	instance := owner.Instance
	unbind, err := dataplane.BindAllocatorMapping(instance)
	require.NoError(t, err)
	defer unbind()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	names := []string{"target", "neighbor"}
	var assignments []l3b.HealthAssignment
	for _, name := range names {
		assignments = append(assignments, l3b.HealthAssignment{
			ID: name, VS: name, Revision: "revision",
			ClockDomain: domain, LeaseMs: 30000,
			Checks: []l3b.HealthCheck{{ID: "probe", Retries: new(uint8(0)), MaxAgeMs: 30000}},
		})
	}
	const maxAge = 2000
	if neighbor == pb.Scheduler_SCHEDULER_HASH {
		assignments[1].Checks[0].MaxAgeMs = maxAge
		assignments[1].Checks[0].Retries = new(uint8(1))
	}
	var reject func() error
	check := cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		if reject != nil {
			return reject()
		}
		return nil
	})
	var observe func()
	publisher, err := l3b.NewHealthPublisher(owner, assignments, check, cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		if observe != nil {
			observe()
		}
	})))
	require.NoError(t, err)
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	_, err = publisher.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
	require.NoError(t, err)

	var bindings []*pb.ObjectRef
	var first, heartbeat *pb.HealthContext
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
		stream, err := publisher.OpenHealthStream(ctx, open)
		require.NoError(t, err)
		header := &pb.HealthContext{AssignmentId: open.AssignmentId, ActivationId: open.ActivationId, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte("revision")}
		if name == "neighbor" {
			first = header
			heartbeat = proto.CloneOf(header)
			heartbeat.Seq++
		}
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		_, err = publisher.SubmitHealthView(ctx, &pb.SubmitHealthViewRequest{
			Context: header,
			Checks:  []*pb.CheckerEvidence{{Vs: ref, Real: real, CheckerId: []byte("probe"), ProbeId: []byte("first"), Success: new(true), ProbeStartedMs: now, ProbeCompletedMs: now}},
		})
		require.NoError(t, err)
	}
	_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Services: checkedService(t, publisher, &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, bindings...)},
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
	var pending *pb.VsStatusPage
	request := &pb.GetVirtualServiceStatusRequest{Name: "target"}
	beforeSample, err := publisher.GetVirtualServiceStatus(ctx, request)
	require.NoError(t, err)
	require.Len(t, beforeSample.Page.Reals, 1)
	var beforeNeighbor, firstNeighbor *pb.VsStatusPage
	neighborRequest := &pb.GetVirtualServiceStatusRequest{Name: "neighbor"}
	if neighbor == pb.Scheduler_SCHEDULER_WLC {
		response, err := publisher.GetVirtualServiceStatus(ctx, neighborRequest)
		require.NoError(t, err)
		beforeNeighbor = response.Page
	}
	if neighbor != pb.Scheduler_SCHEDULER_WLC {
		gen := instance.Cp.CpConfigGen.Load()
		refs := atomic.LoadUint64(&gen.Refcnt)
		checked := make(chan struct{})
		// The error is converted after publication unlocks, before rollback.
		blockRollback := sync.OnceFunc(func() {
			lock := shm.LockPid(&instance.Cp.ConfigLock, int32(os.Getpid()))
			go func() {
				defer close(checked)
				defer lock.Unlock()
				if !assert.Eventually(t, func() bool {
					return atomic.LoadUint64(&gen.Refcnt) == refs
				}, time.Second, time.Millisecond) {
					return
				}
				read, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				_, err := publisher.GetVirtualServiceStatus(read, request)
				assert.NoError(t, err)
				_, err = publisher.GetHealthOutcome(read, &pb.GetHealthOutcomeRequest{Context: first})
				assert.NoError(t, err)
			}()
		})
		reject = func() error {
			current, err := publisher.GetVirtualServiceStatus(ctx, request)
			if assert.NoError(t, err) {
				assert.Equal(t, beforeSample.Page.VsState.Publication, current.Page.VsState.Publication)
				assert.False(t, current.Page.VsState.Wlc.GetApplicable())
				if assert.Len(t, current.Page.Reals, 1) {
					assert.Equal(t, beforeSample.Page.Reals[0].SelectorWeight, current.Page.Reals[0].SelectorWeight)
				}
			}
			_, err = publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "blocked"})
			assert.Equal(t, codes.Unavailable, status.Code(err))
			return sampleRejection(blockRollback)
		}
		require.ErrorContains(t, sample(), "reject sample")
		<-checked
		reject = nil
		current, err := publisher.GetVirtualServiceStatus(ctx, request)
		require.NoError(t, err)
		require.Equal(t, beforeSample.Page.VsState.Publication, current.Page.VsState.Publication)
	}
	observe = func() {
		module, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		assert.NoError(t, err)
		assert.Equal(t, pb.Adoption_ADOPTION_PENDING, module.GetPage().GetAdoption())
		if beforeNeighbor != nil {
			response, err := publisher.GetVirtualServiceStatus(ctx, neighborRequest)
			if assert.NoError(t, err) && assert.Len(t, response.Page.Reals, 1) {
				page := response.Page
				assert.Equal(t, module.GetPage().GetTargetPublication(), page.VsState.Publication)
				if firstNeighbor == nil {
					firstNeighbor = page
					assert.True(t, page.VsState.Wlc.GetApplicable())
					assert.Equal(t, page.VsState.Publication, page.VsState.Wlc.ResultPublication)
				} else {
					assert.NotEqual(t, firstNeighbor.VsState.Publication, page.VsState.Publication)
					assert.True(t, proto.Equal(firstNeighbor.VsState.Wlc, page.VsState.Wlc))
					assert.Equal(t, firstNeighbor.Reals[0].SelectorWeight, page.Reals[0].SelectorWeight)
				}
			}
		}
		current, err := publisher.GetVirtualServiceStatus(ctx, request)
		if assert.NoError(t, err) {
			assert.Equal(t, module.GetPage().GetTargetPublication(), current.Page.VsState.Publication)
			if current.Page.VsState.Wlc.GetApplicable() {
				assert.Nil(t, pending)
				pending = current.Page
			} else {
				assert.Equal(t, beforeSample.Page.VsState.Wlc.ResultPublication, current.Page.VsState.Wlc.ResultPublication)
			}
		}
	}
	require.NoError(t, sample())
	observe = nil
	require.NotNil(t, pending)
	require.Equal(t, pb.Adoption_ADOPTION_PENDING, pending.VsState.Wlc.Adoption)
	require.Equal(t, pending.VsState.Publication, pending.VsState.Wlc.ResultPublication)
	require.True(t, pending.VsState.Wlc.GetApplicable())
	require.Len(t, pending.Reals, 1)
	require.Positive(t, pending.Reals[0].GetSelectorWeight())
	adopted, err := publisher.GetVirtualServiceStatus(ctx, request)
	require.NoError(t, err)
	require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, adopted.Page.VsState.Wlc.Adoption)
	require.Equal(t, pending.VsState.Publication, adopted.Page.VsState.Publication)
	require.NotEmpty(t, pending.VsState.Wlc.SampleId)
	require.NotEmpty(t, pending.VsState.Wlc.InputPublication)
	require.Equal(t, beforeSample.Page.VsState.Wlc.InputPublication, pending.VsState.Wlc.InputPublication)
	if beforeNeighbor != nil {
		require.NotNil(t, firstNeighbor)
		require.NotEqual(t, firstNeighbor.VsState.Publication, pending.VsState.Publication)
		require.NotEmpty(t, firstNeighbor.VsState.Wlc.InputPublication)
		require.Equal(t, beforeNeighbor.VsState.Wlc.InputPublication, firstNeighbor.VsState.Wlc.InputPublication)
		service, err := publisher.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: "parent"})
		require.NoError(t, err)
		require.NotEmpty(t, service.Page.Cohort)
		require.Equal(t, service.Page.Cohort, firstNeighbor.VsState.Wlc.Cohort)
		require.Equal(t, service.Page.Cohort, pending.VsState.Wlc.Cohort)
	}
	require.Equal(t, pending.VsState.Wlc.Cohort, adopted.Page.VsState.Wlc.Cohort)
	require.Equal(t, pending.VsState.Wlc.SampleId, adopted.Page.VsState.Wlc.SampleId)
	require.Len(t, adopted.Page.Reals, 1)
	require.Equal(t, pending.Reals[0].SelectorWeight, adopted.Page.Reals[0].SelectorWeight)
	checkReady := func(page *pb.VsStatusPage, ready bool) {
		t.Helper()
		groups := map[pb.ReadinessScope]*bool{}
		for _, group := range page.VsState.Readiness {
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.Equal(t, page.VsState.Publication, group.Provenance)
			require.NotContains(t, groups, group.Scope)
			groups[group.Scope] = group.Ready
		}
		require.Len(t, groups, 5)
		require.Equal(t, new(true), groups[pb.ReadinessScope_READINESS_SCOPE_SELECTION])
		require.Equal(t, new(true), groups[pb.ReadinessScope_READINESS_SCOPE_SESSION])
		require.Equal(t, &ready, groups[pb.ReadinessScope_READINESS_SCOPE_PUBLICATION])
		require.Equal(t, &ready, groups[pb.ReadinessScope_READINESS_SCOPE_WLC])
		require.Equal(t, &ready, groups[pb.ReadinessScope_READINESS_SCOPE_SERVING])
	}
	checkReady(pending, false)
	checkReady(adopted.Page, true)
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
			require.Same(t, slots[0].Seen.Get(), slots[1].Seen.Get())
			require.Same(t, slots[0].Positions.Get(), slots[1].Positions.Get())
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
				expected := [2]uint64{1, 0}
				if name == "neighbor" {
					expected = [2]uint64{2, 1}
				}
				require.Equal(t, expected[idx], *slots[idx].Counts.Get())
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

	// Hold the switch past the admission budget of the other service.
	disabled, err := publisher.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
		Name: names[0], ExpectedToken: adopted.Page.AcceptedToken,
		Targets: []*pb.SetState{{Real: adopted.Page.Reals[0].Real, Enabled: new(false)}},
	})
	require.NoError(t, err)
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	finished := make(chan struct{})
	var response *pb.HeartbeatHealthResponse
	var heartbeatErr error
	observe = func() {
		observe = nil
		go func() {
			defer close(finished)
			response, heartbeatErr = publisher.HeartbeatHealth(wait, &pb.HeartbeatHealthRequest{Context: heartbeat})
		}()
		select {
		case <-finished:
			t.Errorf("neighbor heartbeat returned before worker switch: %v", heartbeatErr)
		case <-time.After(200 * time.Millisecond):
		}
		assertHealthWriterBusy(t, wait, publisher, first)
		_, err := publisher.GetHealthOutcome(wait, &pb.GetHealthOutcomeRequest{Context: first})
		assert.NoError(t, err)
		_, err = publisher.GetHealthOutcome(wait, &pb.GetHealthOutcomeRequest{Context: heartbeat})
		assert.Equal(t, codes.Unavailable, status.Code(err))
	}
	require.NoError(t, sample())
	select {
	case <-finished:
		require.NoError(t, heartbeatErr)
	case <-wait.Done():
		t.Fatal(wait.Err())
	}
	receipt, err := publisher.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: heartbeat})
	require.NoError(t, err)
	require.NotEmpty(t, response.Outcome.TargetPublication)
	require.Equal(t, response.Outcome.TargetPublication, receipt.Outcome.TargetPublication)

	token := disabled.Accepted.Token
	enabled := true
	checkQueuedHealth(t, publisher, owner, heartbeat, maxAge, func(hold func()) {
		t.Helper()
		updated, err := publisher.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: names[0], ExpectedToken: token,
			Targets: []*pb.SetState{{Real: adopted.Page.Reals[0].Real, Enabled: &enabled}},
		})
		require.NoError(t, err)
		token = updated.Accepted.Token
		enabled = !enabled
		observe = func() {
			observe = nil
			hold()
		}
		require.NoError(t, sample())
	})

	// A delayed worker keeps its slot until completion, without holding the sampler.
	require.NoError(t, sample())
	late, err := instance.Pin()
	require.NoError(t, err)
	defer late.Release()
	service := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(late.LookupObject(objectshm.VirtualServiceObjectType, key(names[0]))))
	slotLate := service.Samples.Get()
	notification := &late.Gen.ConfigGenEctxs.Get().Get().PendingObject
	limited, cancelLate := context.WithTimeout(ctx, 3*time.Second)
	defer cancelLate()
	resultLate := make(chan error, 1)
	go func() { resultLate <- publisher.RecomputeWLC(limited) }()
	require.Eventually(t, func() bool {
		return atomic.SwapUint64(notification, 0) != 0
	}, time.Second, time.Millisecond)
	serial := atomic.LoadUint64(&slotLate.Ticket)
	require.Zero(t, serial&3)
	require.True(t, atomic.CompareAndSwapUint64(&slotLate.Ticket, serial, serial+1))
	require.ErrorContains(t, <-resultLate, "WLC sample still running")
	require.NoError(t, limited.Err())
	require.ErrorContains(t, publisher.RecomputeWLC(limited), "WLC sample still running")
	require.Equal(t, serial+1, atomic.LoadUint64(&slotLate.Ticket))
	// The same table and load as the preceding successful round.
	require.EqualValues(t, 1, slotLate.Valid)
	atomic.StoreUint64(&slotLate.Ticket, serial+2)
	require.NoError(t, publisher.RecomputeWLC(limited))
	require.Equal(t, serial+2, atomic.LoadUint64(&slotLate.Ticket))
	require.NoError(t, sample())
	require.Greater(t, atomic.LoadUint64(&slotLate.Ticket), serial+2)

	// A worker that dies after claiming a slot cannot acknowledge it.
	current, err := instance.Pin()
	require.NoError(t, err)
	defer current.Release()
	target := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(current.LookupObject(objectshm.VirtualServiceObjectType, key(names[0]))))
	require.NotNil(t, target)
	ticket := &target.Samples.Get().Ticket
	pendingObject := &current.Gen.ConfigGenEctxs.Get().Get().PendingObject
	capture, stop := context.WithTimeout(ctx, 3*time.Second)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- publisher.RecomputeWLC(capture)
	}()
	defer func() { stop(); <-done }()
	require.Eventually(t, func() bool {
		return atomic.SwapUint64(pendingObject, 0) != 0
	}, time.Second, time.Millisecond)
	claimed := atomic.LoadUint64(ticket)
	require.Zero(t, claimed&3)
	require.True(t, atomic.CompareAndSwapUint64(ticket, claimed, claimed+1))
	sampleErr := <-done
	require.NoError(t, capture.Err())
	require.Error(t, sampleErr)
	require.Same(t, current.Gen, instance.Cp.CpConfigGen.Load())
}

// A replay takes the stream writer before checking the committed sequence.
func assertHealthWriterBusy(t *testing.T, ctx context.Context, publisher *l3b.ModulePublisher, header *pb.HealthContext) {
	t.Helper()
	assert.Eventually(t, func() bool {
		_, err := publisher.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: header})
		return status.Code(err) == codes.Unavailable
	}, time.Second, time.Millisecond)
}

// A receipt read holds state while the next observation waits for the writer.
// Cancelling the observation must not require the reader to finish first.
func checkHealthCancellation(t *testing.T, ctx context.Context, publisher *l3b.ModulePublisher, owner *agent.Agent, heartbeat *pb.HealthContext, delta *pb.SubmitHealthDeltaRequest) {
	t.Helper()
	pending, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := publisher.SubmitHealthDelta(pending, delta)
		done <- err
	}()
	assertHealthWriterBusy(t, ctx, publisher, heartbeat)
	control := owner.Instance.Cp
	gen := control.CpConfigGen.Load()
	refs := atomic.LoadUint64(&gen.Refcnt)
	if !assert.True(t, atomic.CompareAndSwapUint32(&control.AgentLock.Locked, 0, 1)) {
		cancel()
		<-done
		return
	}
	read := make(chan error, 1)
	go func() {
		_, err := publisher.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: heartbeat})
		read <- err
	}()
	assert.Eventually(t, func() bool {
		return atomic.LoadUint64(&gen.Refcnt) > refs
	}, time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-done:
		assert.Equal(t, codes.Canceled, status.Code(err))
	case <-time.After(time.Second):
		t.Error("cancelled observation still waiting for the receipt reader")
		defer func() { <-done }()
	}
	atomic.StoreUint32(&control.AgentLock.Locked, 0)
	assert.NoError(t, <-read)
}

// The first switch outlives the incoming probe. The second outlives only
// the previous success, so a failed probe cannot extend its eligibility.
func checkQueuedHealth(t *testing.T, publisher *l3b.ModulePublisher, owner *agent.Agent, heartbeat *pb.HealthContext, maxAge uint64, switchWorkers func(func())) {
	t.Helper()
	ctx := t.Context()
	request := &pb.GetVirtualServiceStatusRequest{Name: "neighbor"}
	current, err := publisher.GetVirtualServiceStatus(ctx, request)
	require.NoError(t, err)
	header := proto.CloneOf(heartbeat)
	header.Seq++
	check := &pb.CheckerEvidence{
		Vs: current.Page.Vs, Real: current.Page.Reals[0].Real, CheckerId: []byte("probe"),
		ProbeId: []byte("next"), Success: new(true),
	}
	delta := &pb.SubmitHealthDeltaRequest{Context: header, Checks: []*pb.CheckerEvidence{check}}
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	check.ProbeStartedMs, check.ProbeCompletedMs = now, now
	stale := proto.CloneOf(delta)
	stale.Checks[0].Real.Incarnation[0] ^= 1
	_, err = publisher.SubmitHealthDelta(ctx, stale)
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	generation := func() uint64 { return owner.Instance.Cp.CpConfigGen.Load().Gen }
	var held uint64
	queue := func(expiry uint64) error {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		done := make(chan error, 1)
		switchWorkers(func() {
			held = generation()
			if header.Seq == heartbeat.Seq+1 {
				checkHealthCancellation(t, wait, publisher, owner, heartbeat, delta)
			}
			// A future completion must fail before waiting for the writer.
			future := proto.CloneOf(delta)
			started, err := objectshm.MonotonicMillis()
			assert.NoError(t, err)
			completion := started + uint64(time.Minute.Milliseconds())
			future.Checks[0].ProbeStartedMs = completion - 400
			future.Checks[0].ProbeCompletedMs = completion
			short, stop := context.WithTimeout(wait, 100*time.Millisecond)
			_, err = publisher.SubmitHealthDelta(short, future)
			stop()
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			short, stop = context.WithTimeout(wait, 50*time.Millisecond)
			_, err = publisher.SubmitHealthDelta(short, delta)
			stop()
			assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
			_, err = publisher.GetHealthOutcome(wait, &pb.GetHealthOutcomeRequest{Context: header})
			assert.Equal(t, codes.Unavailable, status.Code(err))
			go func() {
				_, err := publisher.SubmitHealthDelta(wait, delta)
				done <- err
			}()
			assertHealthWriterBusy(t, wait, publisher, heartbeat)
			_, err = publisher.GetVirtualServiceStatus(wait, request)
			assert.NoError(t, err)
			_, err = publisher.GetHealthOutcome(wait, &pb.GetHealthOutcomeRequest{Context: heartbeat})
			assert.NoError(t, err)
			before, err := objectshm.MonotonicMillis()
			assert.NoError(t, err)
			if assert.Less(t, before, expiry) {
				time.Sleep(time.Duration(expiry-before) * time.Millisecond)
			}
		})
		select {
		case err := <-done:
			return err
		case <-wait.Done():
			t.Fatal(wait.Err())
			return wait.Err()
		}
	}
	require.Equal(t, codes.InvalidArgument, status.Code(queue(now+maxAge)))
	require.Equal(t, held, generation())
	current, err = publisher.GetVirtualServiceStatus(ctx, request)
	require.NoError(t, err)
	require.False(t, current.Page.Reals[0].GetHealthEligible())
	_, err = publisher.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: header})
	require.Equal(t, codes.Unavailable, status.Code(err))

	now, err = objectshm.MonotonicMillis()
	require.NoError(t, err)
	start := now - maxAge/2
	check.ProbeStartedMs, check.ProbeCompletedMs = start, start
	retry, err := publisher.SubmitHealthDelta(ctx, delta)
	require.NoError(t, err)
	require.Equal(t, held+1, generation())
	replay, err := publisher.SubmitHealthDelta(ctx, delta)
	require.NoError(t, err)
	require.Equal(t, held+1, generation())
	require.True(t, proto.Equal(retry, replay))
	// A fresh success tolerates one failure. Recover to reset the retry count.
	submit := func(id string, at uint64, success bool) {
		t.Helper()
		header.Seq++
		check.ProbeId, check.Success = []byte(id), &success
		check.ProbeStartedMs, check.ProbeCompletedMs = at, at
		_, err = publisher.SubmitHealthDelta(ctx, delta)
		require.NoError(t, err)
		current, err = publisher.GetVirtualServiceStatus(ctx, request)
		require.NoError(t, err)
		require.True(t, current.Page.Reals[0].GetHealthEligible())
	}
	submit("transient", start+1, false)
	submit("recovered", start+2, true)
	submit("after-recovery", start+3, false)
	submit("healthy", start+4, true)

	now, err = objectshm.MonotonicMillis()
	require.NoError(t, err)
	header.Seq++
	check.ProbeId, check.Success = []byte("failed"), new(false)
	check.ProbeStartedMs, check.ProbeCompletedMs = now, now
	require.NoError(t, queue(current.Page.Reals[0].GetDeadlineMs()))
	require.Equal(t, held+1, generation())
	receipt, err := publisher.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: header})
	require.NoError(t, err)
	current, err = publisher.GetVirtualServiceStatus(ctx, request)
	require.NoError(t, err)
	require.NotEmpty(t, receipt.Outcome.TargetPublication)
	require.Equal(t, receipt.Outcome.TargetPublication, current.Page.VsState.Publication)
	observed, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	require.Less(t, observed, now+maxAge)
	require.False(t, current.Page.Reals[0].GetHealthEligible())
}
