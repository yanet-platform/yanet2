//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"bytes"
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

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/wlc"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_WLCTableIdentity verifies that a bad table binding is
// rejected before a worker can sample a different virtual service.
func Test_ModulePublisher_WLCTableIdentity(t *testing.T) {
	checkWLCTables(t, 1, pb.SchedulerHash)
}

// Test_ModulePublisher_WLCSharedWorkers verifies that two services share the
// worker notifications without mixing their samples or losing either request.
func Test_ModulePublisher_WLCSharedWorkers(t *testing.T) {
	checkWLCTables(t, 2, pb.SchedulerWlc)
}

type sampleRejection func()

func (m sampleRejection) Error() string {
	m()
	return "reject sample"
}

// sampleWLC drives all workers until the round completes, joining it on failure.
func sampleWLC(t *testing.T, publisher *l3b.ModulePublisher, dataplane *nativetest.Dataplane, workers int) error {
	t.Helper()
	request, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	finished := make(chan error, 1)
	go func() {
		defer close(finished)
		finished <- publisher.RecomputeWLC(request)
	}()
	defer func() { cancel(); <-finished }()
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
	names := []string{"target", "neighbor"}
	var reject func() error
	check := cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		if reject != nil {
			return reject()
		}
		return nil
	})
	var observe func()
	publisher := l3b.NewModulePublisher(owner, check, cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		if observe != nil {
			observe()
		}
	})))
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.KindService, "parent")})
	require.NoError(t, err)
	_, err = publisher.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)

	var bindings []*pb.ObjectRefT
	for idx, name := range names {
		scheduler := neighbor
		if idx == 0 {
			scheduler = pb.SchedulerWlc
		}
		service := &pb.VirtualServiceT{
			Name:            name,
			Parent:          &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation},
			Key:             &pb.VsKeyT{Vip: []byte{192, 0, 2, byte(20 + idx)}, Protocol: new(pb.TransportUdp), Port: new(uint32(80))},
			Scheduler:       new(scheduler),
			MaxSessionSlots: new(uint32(1024)),
			SourceBaseIpv4:  []byte{192, 0, 2, 30},
			Reals:           &pb.RealListT{Members: []*pb.RealT{{Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 1}}}}},
		}
		assignReals(service)
		created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
			Vs: service, Permit: permit(pb.KindVirtualService, name), InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		ref := &pb.ObjectRefT{Name: name, Incarnation: created.Accepted.Incarnation}
		bindings = append(bindings, ref)
		initial, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
		require.NoError(t, err)
		require.Len(t, initial.Page.Reals, 1)
		real := initial.Page.Reals[0].Real
		_, err = publisher.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequestT{
			Name: name, ExpectedToken: created.Accepted.Token, Targets: []*pb.SetStateT{{Real: real, Enabled: new(true)}},
		})
		require.NoError(t, err)
		row := created.CreatedReals[0]
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		res, err := publisher.BatchUpdateRealServerState(ctx, operationalBatch(ref, []*pb.RealServerStateT{row}, now+60000, 1))
		require.NoError(t, err)
		require.Nil(t, res.Results[0].Error)
		require.NotEmpty(t, res.Results[0].Targets[0].Token)
	}
	_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequestT{
		Config: &pb.ModuleConfigT{Name: "test", Services: checkedService(t, publisher, &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, bindings...)},
		Permit: permit(pb.KindModuleConfig, "test"),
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
			list, err := publisher.ListSessions(ctx, &pb.ListSessionsRequestT{Name: name})
			require.NoError(t, err)
			require.Len(t, list.Page.Records, []int{1, 3}[idx])
		}
	}
	checkLoads()
	sample := func() error { return sampleWLC(t, publisher, dataplane, workers) }
	// Establish adaptive weights before testing an equal-weight confirmation.
	var pending *pb.VsStatusPageT
	request := &pb.GetVirtualServiceStatusRequestT{Name: "target"}
	beforeSample, err := publisher.GetVirtualServiceStatus(ctx, request)
	require.NoError(t, err)
	require.Len(t, beforeSample.Page.Reals, 1)
	var beforeNeighbor, firstNeighbor *pb.VsStatusPageT
	neighborRequest := &pb.GetVirtualServiceStatusRequestT{Name: "neighbor"}
	if neighbor == pb.SchedulerWlc {
		response, err := publisher.GetVirtualServiceStatus(ctx, neighborRequest)
		require.NoError(t, err)
		beforeNeighbor = response.Page
	}
	if neighbor != pb.SchedulerWlc {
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
				_, err = publisher.ListRealServerStates(read, &pb.ListRealServerStatesRequestT{Vs: bindings[1]})
				assert.NoError(t, err)
			}()
		})
		reject = func() error {
			current, err := publisher.GetVirtualServiceStatus(ctx, request)
			if assert.NoError(t, err) {
				assert.Equal(t, beforeSample.Page.VsState.Publication, current.Page.VsState.Publication)
				assert.False(t, pb.Value(current.Page.VsState.Wlc.Applicable))
				if assert.Len(t, current.Page.Reals, 1) {
					assert.Equal(t, beforeSample.Page.Reals[0].SelectorWeight, current.Page.Reals[0].SelectorWeight)
				}
			}
			_, err = publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: "blocked"})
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
		module, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequestT{Name: "test"})
		assert.NoError(t, err)
		assert.Equal(t, pb.AdoptionPending, module.Page.Adoption)
		if beforeNeighbor != nil {
			response, err := publisher.GetVirtualServiceStatus(ctx, neighborRequest)
			if assert.NoError(t, err) && assert.Len(t, response.Page.Reals, 1) {
				page := response.Page
				assert.Equal(t, module.Page.TargetPublication, page.VsState.Publication)
				if firstNeighbor == nil {
					firstNeighbor = page
					assert.True(t, pb.Value(page.VsState.Wlc.Applicable))
					assert.Equal(t, page.VsState.Publication, page.VsState.Wlc.ResultPublication)
				} else {
					assert.NotEqual(t, firstNeighbor.VsState.Publication, page.VsState.Publication)
					assert.True(t, pb.Equal(firstNeighbor.VsState.Wlc, page.VsState.Wlc))
					assert.Equal(t, firstNeighbor.Reals[0].SelectorWeight, page.Reals[0].SelectorWeight)
				}
			}
		}
		current, err := publisher.GetVirtualServiceStatus(ctx, request)
		if assert.NoError(t, err) {
			assert.Equal(t, module.Page.TargetPublication, current.Page.VsState.Publication)
			if pb.Value(current.Page.VsState.Wlc.Applicable) {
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
	require.Equal(t, pb.AdoptionPending, pending.VsState.Wlc.Adoption)
	require.Equal(t, pending.VsState.Publication, pending.VsState.Wlc.ResultPublication)
	require.True(t, pb.Value(pending.VsState.Wlc.Applicable))
	require.Len(t, pending.Reals, 1)
	require.Positive(t, pb.Value(pending.Reals[0].SelectorWeight))
	adopted, err := publisher.GetVirtualServiceStatus(ctx, request)
	require.NoError(t, err)
	require.Equal(t, pb.AdoptionAdopted, adopted.Page.VsState.Wlc.Adoption)
	require.Equal(t, pending.VsState.Publication, adopted.Page.VsState.Publication)
	require.NotEmpty(t, pending.VsState.Wlc.SampleId)
	require.NotEmpty(t, pending.VsState.Wlc.InputPublication)
	require.Equal(t, beforeSample.Page.VsState.Wlc.InputPublication, pending.VsState.Wlc.InputPublication)
	if beforeNeighbor != nil {
		require.NotNil(t, firstNeighbor)
		require.NotEqual(t, firstNeighbor.VsState.Publication, pending.VsState.Publication)
		require.NotEmpty(t, firstNeighbor.VsState.Wlc.InputPublication)
		require.Equal(t, beforeNeighbor.VsState.Wlc.InputPublication, firstNeighbor.VsState.Wlc.InputPublication)
		service, err := publisher.GetServiceStatus(ctx, &pb.GetServiceStatusRequestT{Name: "parent"})
		require.NoError(t, err)
		require.NotEmpty(t, service.Page.Cohort)
		require.Equal(t, service.Page.Cohort, firstNeighbor.VsState.Wlc.Cohort)
		require.Equal(t, service.Page.Cohort, pending.VsState.Wlc.Cohort)
	}
	require.Equal(t, pending.VsState.Wlc.Cohort, adopted.Page.VsState.Wlc.Cohort)
	require.Equal(t, pending.VsState.Wlc.SampleId, adopted.Page.VsState.Wlc.SampleId)
	require.Len(t, adopted.Page.Reals, 1)
	require.Equal(t, pending.Reals[0].SelectorWeight, adopted.Page.Reals[0].SelectorWeight)
	checkReady := func(page *pb.VsStatusPageT, ready bool) {
		t.Helper()
		groups := map[pb.ReadinessScope]*bool{}
		for _, group := range page.VsState.Readiness {
			require.Equal(t, pb.AvailabilityAvailable, group.Availability)
			require.Equal(t, page.VsState.Publication, group.Provenance)
			require.NotContains(t, groups, group.Scope)
			groups[group.Scope] = group.Ready
		}
		require.Len(t, groups, 5)
		require.Equal(t, new(true), groups[pb.ReadinessScopeSelection])
		require.Equal(t, new(true), groups[pb.ReadinessScopeSession])
		require.Equal(t, &ready, groups[pb.ReadinessScopePublication])
		require.Equal(t, &ready, groups[pb.ReadinessScopeWlc])
		require.Equal(t, &ready, groups[pb.ReadinessScopeServing])
	}
	checkReady(pending, false)
	checkReady(adopted.Page, true)
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	key := func(name string) string { return fmt.Sprintf("vs-%x", sha256.Sum256([]byte(name))) }
	if neighbor == pb.SchedulerWlc {
		roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
		require.Len(t, roots, workers)
		request, cancel := context.WithTimeout(ctx, 3*time.Second)
		finished := make(chan error, 1)
		go func() {
			defer close(finished)
			finished <- publisher.RecomputeWLC(request)
		}()
		defer func() { cancel(); <-finished }()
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
			status, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
			require.NoError(t, err)
			require.Equal(t, pb.WlcFreshnessFresh, status.Page.VsState.Wlc.Freshness)
			require.NotEmpty(t, status.Page.VsState.Wlc.ConfirmationId)
		}
		checkLoads()
		// With no eligible servers, only the second sample can confirm an
		// active empty result. The first must replace the fallback.
		readTarget := func() *pb.VsStatusPageT {
			t.Helper()
			response, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: names[0]})
			require.NoError(t, err)
			return response.Page
		}
		active := readTarget()
		_, err = publisher.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequestT{
			Name: names[0], ExpectedToken: active.AcceptedToken,
			Targets: []*pb.SetStateT{{Real: active.Reals[0].Real, Enabled: new(false)}},
		})
		require.NoError(t, err)
		fallback := readTarget().VsState
		require.False(t, pb.Value(fallback.Wlc.Applicable))
		require.NoError(t, sample())
		empty := readTarget().VsState
		require.NotEqual(t, fallback.Publication, empty.Publication)
		require.True(t, pb.Value(empty.Wlc.Applicable))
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
		_, err := publisher.ListSessions(ctx, &pb.ListSessionsRequestT{Name: names[0]})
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
	// A delayed worker keeps its slot until completion, without holding the sampler.
	require.NoError(t, sample())
	late, err := instance.Pin()
	require.NoError(t, err)
	defer late.Release()
	service := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(late.LookupObject(objectshm.VirtualServiceObjectType, key(names[0]))))
	slotLate := service.Samples.Get()
	notification := &late.Gen.ConfigGenEctxs.Get().Get().PendingObject
	limited, cancelLate := context.WithTimeout(ctx, 3*time.Second)
	resultLate := make(chan error, 1)
	go func() {
		defer close(resultLate)
		resultLate <- publisher.RecomputeWLC(limited)
	}()
	defer func() { cancelLate(); <-resultLate }()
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

// Test_ModulePublisher_WLCExactWeights verifies that WLC weights follow the
// real identity when one virtual service has two reals with unequal loads.
func Test_ModulePublisher_WLCExactWeights(t *testing.T) {
	ctx := t.Context()
	const workers = 1
	dataplane := nativeDataplaneWorkers(t, workers)
	owner := dataplane.AttachAgent(t, "l3b", 16<<20)
	instance := owner.Instance
	unbind, err := dataplane.BindAllocatorMapping(instance)
	require.NoError(t, err)
	defer unbind()
	require.NoError(t, cpconfig.UpdateModules(instance, nil, cpconfig.WithDelivery(dataplane.Deliver)))
	publisher := l3b.NewModulePublisher(owner, cpconfig.WithDelivery(dataplane.Deliver))
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.KindService, "parent")})
	require.NoError(t, err)
	_, err = publisher.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)

	const name = "target"
	keyA := &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 1}}
	keyB := &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 2}}
	service := &pb.VirtualServiceT{
		Name:            name,
		Parent:          &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation},
		Key:             &pb.VsKeyT{Vip: []byte{192, 0, 2, 20}, Protocol: new(pb.TransportUdp), Port: new(uint32(80))},
		Scheduler:       new(pb.SchedulerWlc),
		WlcPower:        new(uint32(3)),
		MaxSessionSlots: new(uint32(1024)),
		SourceBaseIpv4:  []byte{192, 0, 2, 30},
		Reals: &pb.RealListT{Members: []*pb.RealT{
			{Key: keyB}, {Key: keyA},
		}},
	}
	assignReals(service)
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
		Vs: service, Permit: permit(pb.KindVirtualService, name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRefT{Name: name, Incarnation: created.Accepted.Incarnation}
	initial, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
	require.NoError(t, err)
	require.Len(t, initial.Page.Reals, 2)

	var realA, realB *pb.RealRefT
	var targets []*pb.SetStateT
	for _, row := range initial.Page.Reals {
		require.Len(t, row.Real.Incarnation, 32)
		switch {
		case pb.Equal(row.Real.Key, keyA):
			realA = row.Real
		case pb.Equal(row.Real.Key, keyB):
			realB = row.Real
		}
		targets = append(targets, &pb.SetStateT{Real: row.Real, Enabled: new(true)})
	}
	require.NotNil(t, realA)
	require.NotNil(t, realB)
	require.NotEqual(t, realA.Incarnation, realB.Incarnation)
	_, err = publisher.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequestT{
		Name: name, ExpectedToken: created.Accepted.Token, Targets: targets,
	})
	require.NoError(t, err)
	updateWeights := func(weightA, weightB uint32) {
		t.Helper()
		states, err := publisher.ListRealServerStates(ctx, &pb.ListRealServerStatesRequestT{Vs: ref})
		require.NoError(t, err)
		require.Len(t, states.States, 2)
		var rowA, rowB *pb.RealServerStateT
		for _, row := range states.States {
			switch {
			case pb.Equal(row.Real, realA):
				rowA = row
			case pb.Equal(row.Real, realB):
				rowB = row
			}
		}
		require.NotNil(t, rowA)
		require.NotNil(t, rowB)
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		batch := operationalBatch(ref, []*pb.RealServerStateT{rowA, rowB}, now+60000, weightA, weightB)
		res, err := publisher.BatchUpdateRealServerState(ctx, batch)
		require.NoError(t, err)
		require.Len(t, res.Results, 1)
		require.Nil(t, res.Results[0].Error)
		require.Len(t, res.Results[0].Targets, 2)
		for _, target := range res.Results[0].Targets {
			require.NotEmpty(t, target.Token)
		}
	}
	updateWeights(1, 0)
	_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequestT{
		Config: &pb.ModuleConfigT{Name: "test", Services: checkedService(t, publisher, &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ref)},
		Permit: permit(pb.KindModuleConfig, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	send := func(port uint16) {
		t.Helper()
		frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", port, 80)
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
	}
	send(12000)
	updateWeights(0, 1)
	for port := range 3 {
		send(uint16(12001 + port))
	}
	updateWeights(1, 1)
	checkLoads := func() {
		t.Helper()
		list, err := publisher.ListSessions(ctx, &pb.ListSessionsRequestT{Name: name})
		require.NoError(t, err)
		require.Len(t, list.Page.Records, 4)
		bindings := map[uint32]*pb.RealRefT{}
		for _, record := range list.Page.Records {
			bindings[pb.Value(record.Key.ClientPort)] = record.Real
		}
		require.Equal(t, map[uint32]*pb.RealRefT{12000: realA, 12001: realB, 12002: realB, 12003: realB}, bindings)
	}
	checkLoads()
	require.NoError(t, sampleWLC(t, publisher, dataplane, workers))
	checkLoads()
	final, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
	require.NoError(t, err)
	require.Equal(t, pb.AdoptionAdopted, final.Page.VsState.Wlc.Adoption)
	require.True(t, pb.Value(final.Page.VsState.Wlc.Applicable))
	require.Equal(t, pb.WlcFreshnessFresh, final.Page.VsState.Wlc.Freshness)
	require.Equal(t, final.Page.VsState.Publication, final.Page.VsState.Wlc.ResultPublication)
	require.Len(t, final.Page.Reals, 2)
	require.Len(t, final.Page.Groups, 3)
	// IPv4, network address, absent port, big-endian length and incarnation.
	keys := []string{
		"\x04\xc0\x00\x02\x01\x00\x00\x20" + string(realA.Incarnation),
		"\x04\xc0\x00\x02\x02\x00\x00\x20" + string(realB.Incarnation),
	}
	seen := [2]bool{}
	for idx, row := range final.Page.Reals {
		require.EqualValues(t, 1, row.ConfiguredWeight)
		require.NotNil(t, row.SelectorWeight)
		label := string(final.Page.Groups[idx+1].SemanticId)
		switch {
		case pb.Equal(row.Real, realA):
			require.EqualValues(t, 2, *row.SelectorWeight)
			require.Equal(t, "real:"+keys[0], label)
			seen[0] = true
		case pb.Equal(row.Real, realB):
			require.EqualValues(t, 1, *row.SelectorWeight)
			require.Equal(t, "real:"+keys[1], label)
			seen[1] = true
		}
	}
	require.Equal(t, [2]bool{true, true}, seen)

	// Replay the fixture in A/B order, independent of the published server order.
	var selector *wlc.Selector
	var expected []uint32
	for _, weights := range [][]uint32{{0, 0}, {1, 0}, {0, 1}, {1, 1}, {2, 1}} {
		selector, expected, err = wlc.Build(selector, keys, weights)
		require.NoError(t, err)
	}
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	object := generation.LookupObject(objectshm.VirtualServiceObjectType, fmt.Sprintf("vs-%x", sha256.Sum256([]byte(name))))
	require.NotNil(t, object)
	working := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(object)).VirtualService
	require.EqualValues(t, 2, working.RealServerCount)
	servers := unsafe.Slice(working.RealServers.Get(), working.RealServerCount)
	order := make([]uint32, 2)
	for idx := range servers {
		require.EqualValues(t, objectshm.IPv4, servers[idx].Type)
		require.Zero(t, servers[idx].PortPresent)
		address := (*layout.Net4Addr)(unsafe.Pointer(&servers[idx].DestinationAddr)).Bytes
		switch {
		case bytes.Equal(servers[idx].Incarnation[:], realA.Incarnation):
			require.Equal(t, keyA.DestinationAddress, address[:])
			order[idx] = 0
		case bytes.Equal(servers[idx].Incarnation[:], realB.Incarnation):
			require.Equal(t, keyB.DestinationAddress, address[:])
			order[idx] = 1
		default:
			t.Fatalf("unknown real at index %d", idx)
		}
	}
	require.NotEqual(t, order[0], order[1])
	ring := &working.RealRing
	require.EqualValues(t, 2*wlc.CellsPerReal, ring.Count)
	require.Equal(t, ring.Capacity, ring.Count)
	require.Len(t, expected, int(ring.Count))
	for idx, server := range unsafe.Slice(ring.ServerIndexes.Get(), ring.Count) {
		require.Less(t, server, working.RealServerCount)
		require.Equal(t, expected[idx], order[server], "slot %d", idx)
	}
}
