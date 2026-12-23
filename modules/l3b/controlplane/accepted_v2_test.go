package l3b_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_DrainBack pins two generations across demotion and
// detachment. A reader from either generation must block reuse of the layer.
func Test_ModulePublisher_DrainBack(t *testing.T) {
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	refuse := false
	publisher := l3b.NewModulePublisher(owner, delivery, cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		if refuse {
			return status.Error(codes.Unavailable, "refused")
		}
		return nil
	}))
	ctx := t.Context()
	const name = "layers"
	prepare := func(kind pb.Kind) []byte {
		t.Helper()
		permit, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return permit.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: prepare(pb.Kind_KIND_SERVICE)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Name = name
	service.Parent = &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation}
	service.MaxSessionSlots = new(uint32(1024))
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE), InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	first, err := instance.Pin()
	require.NoError(t, err)
	defer first.Release()
	var table *layout.L3bSessionTableObject
	for _, entry := range first.Objects() {
		if entry.Type == objectshm.SessionTableObjectType {
			table = (*layout.L3bSessionTableObject)(unsafe.Pointer(first.LookupObject(entry.Type, entry.Name)))
		}
	}
	require.NotNil(t, table)
	old := table.Table.Head.Load()
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	old.Counters(1)[0].MaxDeadline = now + 500
	request := &pb.ResizeVirtualServiceSessionsRequest{Name: name, ExpectedToken: created.Accepted.Token, NewSlots: new(uint32(128))}
	before := owner.FreeSize()
	refuse = true
	_, err = publisher.ResizeVirtualServiceSessions(ctx, request)
	require.Equal(t, codes.Unavailable, status.Code(err))
	refuse = false
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = publisher.ResizeVirtualServiceSessions(cancelled, request)
	require.Equal(t, codes.Canceled, status.Code(err))
	require.Same(t, old, table.Table.Head.Load())
	require.Equal(t, before, owner.FreeSize())
	grown, err := publisher.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	second, err := instance.Pin()
	require.NoError(t, err)
	defer second.Release()
	front := table.Table.Head.Load()
	require.NoError(t, publisher.ReclaimSessions(ctx))
	require.Same(t, old, front.Next.Load())
	draining, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name})
	require.NoError(t, err)
	require.Equal(t, pb.CleanupPhase_CLEANUP_PHASE_EXPIRY, draining.Page.VsState.Cleanup.Phase)
	require.Equal(t, draining.Page.VsState.Publication, draining.Page.VsState.Cleanup.Provenance)
	require.Eventually(t, func() bool {
		now, err := objectshm.MonotonicMillis()
		return err == nil && now >= old.Counters(1)[0].MaxDeadline
	}, 2*time.Second, 10*time.Millisecond)
	refuse = true
	require.Error(t, publisher.ReclaimSessions(ctx))
	require.Same(t, old, front.Next.Load())
	require.Nil(t, table.Table.Stale.Load())
	expired, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name})
	require.NoError(t, err)
	require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, expired.Page.VsState.Cleanup.Availability)
	require.Equal(t, new(old.IndexSize), expired.Page.VsState.BackSlots)
	refuse = false
	require.NoError(t, publisher.ReclaimSessions(ctx))
	require.Nil(t, front.Next.Load())
	require.Same(t, old, table.Table.Stale.Load())
	request.ExpectedToken, request.NewSlots = grown.Accepted.Token, new(uint32(256))
	_, err = publisher.ResizeVirtualServiceSessions(ctx, request)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	second.Release()
	require.NoError(t, publisher.ReclaimSessions(ctx))
	require.Same(t, old, table.Table.Stale.Load())
	first.Release()
	before = owner.FreeSize()
	require.NoError(t, publisher.ReclaimSessions(ctx))
	require.Nil(t, table.Table.Stale.Load())
	require.Greater(t, owner.FreeSize(), before)
	_, err = publisher.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	require.EqualValues(t, 256, table.Table.Head.Load().IndexSize)
	require.NoError(t, publisher.ReclaimSessions(ctx))
	require.Nil(t, table.Table.Head.Load().Next.Load(), "empty back can drain immediately")
}

// Test_ModulePublisher_RetiresObjects checks the original generation while
// a replacement and a deletion retire both versions and their shared table.
func Test_ModulePublisher_RetiresObjects(t *testing.T) {
	for _, scenario := range []string{"same_owner", "successor", "takeover_after_delete"} {
		t.Run(scenario, func(t *testing.T) {
			dataplane := nativeDataplane(t)
			instance := dataplane.Instance()
			delivery := cpconfig.WithDelivery(dataplane.Deliver)
			require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
			owner, err := agent.Attach(instance, "l3b", 16<<20)
			require.NoError(t, err)
			baseline := owner.FreeSize()
			publisher := l3b.NewModulePublisher(owner, delivery)
			ctx := t.Context()
			const name = "retirement"
			prepare := func(kind pb.Kind) []byte {
				grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
				require.NoError(t, err)
				return grant.GetPermit()
			}
			parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: prepare(pb.Kind_KIND_SERVICE)})
			require.NoError(t, err)
			fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
			service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
			require.NoError(t, err)
			service.Name = name
			service.Parent = &pb.ObjectRef{Name: name, Incarnation: parent.GetAccepted().GetIncarnation()}
			service.MaxSessionSlots = new(uint32(1024))
			created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
				Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE), InitialSessionSlots: new(uint32(64)),
			})
			require.NoError(t, err)
			original, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
			require.NoError(t, err)
			reader, err := instance.Pin()
			require.NoError(t, err)
			defer reader.Release()
			attachSuccessor := func() {
				t.Helper()
				owner, err = agent.Attach(instance, "l3b", 16<<20)
				require.NoError(t, err)
				baseline = owner.FreeSize()
				publisher = l3b.NewModulePublisher(owner, delivery)
				group, err := publisher.GetService(ctx, &pb.GetServiceRequest{Name: name})
				require.NoError(t, err)
				parent.Accepted = group.GetPage().GetAccepted()
			}
			if scenario == "successor" {
				attachSuccessor()
				current, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
				require.NoError(t, err)
				created.Accepted = current.GetPage().GetAccepted()
			}
			service.Metadata = new("next")
			updated, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{
				Vs: service, ExpectedToken: created.GetAccepted().GetToken(),
			})
			require.NoError(t, err)
			_, err = publisher.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{
				Name: name, ExpectedToken: updated.GetAccepted().GetToken(),
			})
			require.NoError(t, err)
			var found bool
			for _, entry := range reader.Objects() {
				if entry.Type != "l3b_virtual_service" || !strings.HasPrefix(entry.Name, "vs-") {
					continue
				}
				found = true
				object := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(reader.LookupObject(entry.Type, entry.Name)))
				require.Equal(t, original.GetPage().GetChunk(), unsafe.Slice(object.AcceptedExport.Get(), object.ExportSize))
				table := object.VirtualService.SessionTable.Get()
				require.Same(t, reader.LookupObject("l3b_session_table", entry.Name), &table.CpObject)
				require.Equal(t, uint32(64), table.Table.Head.Load().IndexSize)
			}
			require.True(t, found)
			pinned := &pb.GetVirtualServiceStatusRequest{Name: name, Incarnation: updated.Accepted.Incarnation}
			if scenario == "takeover_after_delete" {
				previous := publisher
				page, err := previous.GetVirtualServiceStatus(ctx, pinned)
				require.NoError(t, err)
				require.Equal(t, pb.CleanupPhase_CLEANUP_PHASE_READER_SAFETY, page.Page.VsState.Cleanup.Phase)
				attachSuccessor()
				_, err = previous.GetVirtualServiceStatus(ctx, pinned)
				require.Equal(t, codes.Unavailable, status.Code(err))
			}
			checkCleanup := func(phase pb.CleanupPhase) {
				t.Helper()
				response, err := publisher.GetVirtualServiceStatus(ctx, pinned)
				if scenario != "same_owner" {
					require.Equal(t, codes.NotFound, status.Code(err))
					return
				}
				require.NoError(t, err)
				require.Equal(t, pinned.Incarnation, response.Page.Vs.Incarnation)
				require.True(t, proto.Equal(service.Parent, response.Page.Parent))
				require.Empty(t, response.Page.AcceptedToken)
				require.True(t, response.Page.End.Complete)
				require.Equal(t, phase, response.Page.VsState.Cleanup.Phase)
			}
			checkCleanup(pb.CleanupPhase_CLEANUP_PHASE_READER_SAFETY)
			recreated, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
				Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE), InitialSessionSlots: new(uint32(64)),
			})
			require.NoError(t, err)
			require.NotEqual(t, pinned.Incarnation, recreated.Accepted.Incarnation)
			checkCleanup(pb.CleanupPhase_CLEANUP_PHASE_READER_SAFETY)
			reader.Release()
			checkCleanup(pb.CleanupPhase_CLEANUP_PHASE_RECLAMATION)
			_, err = publisher.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{
				Name: name, ExpectedToken: recreated.Accepted.Token,
			})
			require.NoError(t, err)
			_, err = publisher.GetVirtualServiceStatus(ctx, pinned)
			require.Equal(t, codes.NotFound, status.Code(err))
			_, err = publisher.DeleteService(ctx, &pb.DeleteServiceRequest{
				Name: name, ExpectedToken: parent.GetAccepted().GetToken(),
			})
			require.NoError(t, err)
			require.Nil(t, owner.Agent.Prev.Get())
			require.Equal(t, baseline, owner.FreeSize(), "retained bytes: %d", baseline-owner.FreeSize())
		})
	}
}

// Test_ModulePublisher_AcceptedVirtualService verifies that updates and a
// new attachment retain the same registered session table and module link.
func Test_ModulePublisher_AcceptedVirtualService(t *testing.T) {
	dataplane := nativeDataplane(t)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	refuse := false
	attach := func() *l3b.ModulePublisher {
		owner, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
		require.NoError(t, err)
		return l3b.NewModulePublisher(owner, delivery, cpconfig.WithGenerationCheck(func(old, next *layout.CpConfigGen) error {
			if refuse {
				return status.Error(codes.Unavailable, "publication refused")
			}
			return nil
		}))
	}
	ctx := t.Context()
	publisher := attach()
	name := strings.Repeat("q", 255)
	prepare := func(kind pb.Kind) []byte {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.GetPermit()
	}
	grant := prepare(pb.Kind_KIND_VIRTUAL_SERVICE)
	_, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: grant})
	require.Equal(t, codes.Aborted, status.Code(err))
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: prepare(pb.Kind_KIND_SERVICE)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Name = name
	service.MaxSessionSlots = new(uint32(1024))
	service.Parent = &pb.ObjectRef{Name: name, Incarnation: parent.GetAccepted().GetIncarnation()}
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: grant, InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	read := func() *pb.SnapshotPage {
		response, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		return response.GetPage()
	}
	initial := read()
	require.True(t, proto.Equal(created.GetAccepted(), initial.GetAccepted()))
	descriptor, slots, states, err := pb.DecodeVirtualServiceExport(initial.GetChunk())
	require.NoError(t, err)
	require.Nil(t, service.SourceBaseIpv6)
	materialized := proto.CloneOf(service)
	materialized.SourceBaseIpv6 = make([]byte, 16)
	require.True(t, proto.Equal(materialized, descriptor))
	require.Equal(t, uint32(64), slots)
	require.Len(t, states, 2)
	require.False(t, *states[0].AdminEnabled)
	require.Nil(t, states[0].Real.Key.Port)
	require.NotNil(t, states[1].Real.Key.Port)
	beforeReplay, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	defaults := proto.CloneOf(service)
	defaults.Ops = new(false)
	defaults.WlcPower = new(uint32(0))
	defaults.SourceBaseIpv6 = make([]byte, 16)
	defaults.Encapsulation = pb.Encapsulation_ENCAPSULATION_IPIP.Enum()
	defaults.SessionTimeouts = &pb.SessionTimeouts{Udp: new(uint32(60_000)), Other: new(uint32(60_000))}
	repeated, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: defaults, ExpectedToken: created.GetAccepted().GetToken()})
	require.NoError(t, err)
	require.True(t, proto.Equal(created.GetAccepted(), repeated.GetAccepted()))
	require.True(t, proto.Equal(initial, read()))
	afterReplay, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	require.Equal(t, beforeReplay, afterReplay)
	lookupTable := func() *layout.L3bSessionTableObject {
		generation, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer generation.Release()
		var found *layout.L3bSessionTableObject
		for _, entry := range generation.Objects() {
			if entry.Type != "l3b_session_table" {
				continue
			}
			require.Nil(t, found)
			found = (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
			working := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject("l3b_virtual_service", entry.Name)))
			require.NotNil(t, working)
			require.Same(t, found, working.VirtualService.SessionTable.Get())
			require.Equal(t, slots, found.Table.Head.Load().IndexSize)
			require.Equal(t, uint32(2), working.VirtualService.RealServerCount)
			reals := unsafe.Slice(working.VirtualService.RealServers.Get(), working.VirtualService.RealServerCount)
			current, _, currentStates, err := pb.DecodeVirtualServiceExport(unsafe.Slice(working.AcceptedExport.Get(), working.ExportSize))
			require.NoError(t, err)
			for idx, member := range current.GetReals().GetMembers() {
				require.Equal(t, member.GetKey().Port != nil, reals[idx].PortPresent == 1)
				require.EqualValues(t, member.GetKey().GetPort(), reals[idx].Port)
				for _, state := range currentStates {
					if proto.Equal(state.Real.GetKey(), member.GetKey()) {
						require.Equal(t, state.Real.GetIncarnation(), reals[idx].Incarnation[:])
					}
				}
				require.Zero(t, reals[idx].EligibleUntilMs)
				require.Zero(t, reals[idx].State)
			}
		}
		require.NotNil(t, found)
		return found
	}
	original := lookupTable()
	members, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: service.GetParent()})
	require.NoError(t, err)
	require.Len(t, members.GetPage().GetMembers(), 1)
	require.Equal(t, created.GetAccepted().GetIncarnation(), members.GetPage().GetMembers()[0].GetIncarnation())
	moduleGrant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "test"})
	require.NoError(t, err)
	target := &pb.ObjectRef{Name: name, Incarnation: []byte("stale")}
	config := &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{Members: []*pb.ObjectRef{target}}, Metadata: new("first")}
	createModule := &pb.CreateModuleConfigRequest{Config: config, Permit: moduleGrant.GetPermit()}
	_, err = publisher.CreateModuleConfig(ctx, createModule)
	require.Equal(t, codes.Aborted, status.Code(err))
	target.Incarnation = created.GetAccepted().GetIncarnation()
	module, err := publisher.CreateModuleConfig(ctx, createModule)
	require.NoError(t, err)
	moduleRef := &pb.ObjectRef{Name: config.Name, Incarnation: module.Accepted.Incarnation}
	scope := &pb.ListScope{Module: moduleRef, Service: service.Parent, Vs: target}
	projections := []pb.Include{pb.Include_INCLUDE_CONFIGURATION, pb.Include_INCLUDE_RUNTIME}
	inventory := func() *pb.Observations {
		t.Helper()
		response, err := l3b.NewServiceV2(publisher).ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{
			Module: moduleRef, Include: []pb.Include{pb.Include_INCLUDE_CONFIGURATION, pb.Include_INCLUDE_READINESS},
		})
		require.NoError(t, err)
		require.Len(t, response.Page.Members, 1)
		row := response.Page.Members[0]
		want := &pb.VirtualServiceDescriptor{Config: descriptor, InitialSessionSlots: &slots}
		for _, state := range states {
			want.PermanentWeights = append(want.PermanentWeights, &pb.SetWeight{Real: state.Real, Weight: &state.ConfiguredWeight})
			want.AdministrativeStates = append(want.AdministrativeStates, &pb.SetState{Real: state.Real, Enabled: state.AdminEnabled})
		}
		require.True(t, proto.Equal(want, row.Configuration.GetVs()))
		require.Equal(t, new(uint32(0)), row.Observations.Runtime.FrontOccupiedSlots)
		require.Equal(t, pb.Availability_AVAILABILITY_NOT_APPLICABLE, row.Observations.Runtime.Cleanup.Availability)
		return row.Observations
	}
	t.Run("missing session front", func(t *testing.T) {
		front := original.Table.Head.Load()
		original.Table.Head.Store(nil)
		defer original.Table.Head.Store(front)
		_, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name})
		require.Equal(t, codes.Unavailable, status.Code(err))
		response, err := l3b.NewServiceV2(publisher).ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{
			Module: moduleRef, Include: []pb.Include{pb.Include_INCLUDE_READINESS},
		})
		require.NoError(t, err)
		runtime := response.Page.Members[0].Observations.Runtime
		require.Nil(t, runtime.FrontOccupiedSlots)
		require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, runtime.Cleanup.Availability)
	})
	disabled := inventory()
	require.Equal(t, new(uint32(0)), disabled.ActiveReals)
	require.Equal(t, new(false), disabled.VipStatus[0].Ready)
	modulesReady, err := l3b.NewServiceV2(publisher).ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{
		Module: moduleRef, Include: []pb.Include{pb.Include_INCLUDE_READINESS},
	})
	require.NoError(t, err)
	require.Len(t, modulesReady.Page.Members, 1)
	moduleEvidence := modulesReady.Page.Members[0].Observations
	require.Equal(t, pb.PolicyState_POLICY_STATE_UNKNOWN, moduleEvidence.Policy)
	require.Equal(t, new(uint32(0)), moduleEvidence.ActiveReals)
	require.Equal(t, new(uint32(0)), moduleEvidence.ReadyVips)
	require.Len(t, moduleEvidence.VipStatus, 1)
	require.Equal(t, descriptor.Key.Vip, moduleEvidence.VipStatus[0].Vip)
	require.Equal(t, new(false), moduleEvidence.VipStatus[0].Ready)
	for _, gap := range disabled.Unavailable {
		require.NotEqual(t, "active_reals", gap.Field)
	}
	firstReal, err := publisher.ListReals(ctx, &pb.ListRealsRequest{Scope: scope, Include: projections, Limit: 1})
	require.NoError(t, err)
	require.Len(t, firstReal.Rows, 1)
	require.True(t, proto.Equal(firstReal.Rows[0].Hierarchy, scope))
	require.True(t, proto.Equal(firstReal.Rows[0].AcceptedVs, created.Accepted))
	require.True(t, proto.Equal(firstReal.Rows[0].Real.Key, firstReal.Rows[0].Configuration.Key))
	require.Nil(t, firstReal.Rows[0].Runtime.HealthEligible)
	require.Equal(t, new(false), firstReal.Rows[0].Runtime.EffectiveEnabled)
	continuation := &pb.ListRealsRequest{Scope: scope, Include: []pb.Include{pb.Include_INCLUDE_RUNTIME}, Cursor: firstReal.End.NextCursor}
	_, err = publisher.ListReals(ctx, continuation)
	require.Equal(t, codes.Aborted, status.Code(err))
	continuation.Include = append(continuation.Include, pb.Include_INCLUDE_CONFIGURATION)
	lastReal, err := publisher.ListReals(ctx, continuation)
	require.NoError(t, err)
	require.True(t, lastReal.End.Complete)
	require.Len(t, lastReal.Rows, 1)
	require.NotEqual(t, firstReal.Rows[0].Real.Incarnation, lastReal.Rows[0].Real.Incarnation)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = publisher.ListReals(cancelled, continuation)
	require.Equal(t, codes.Canceled, status.Code(err))
	state := &pb.UpdateRealServerStateRequest{Name: name, ExpectedToken: initial.GetAccepted().GetToken(), Targets: []*pb.SetState{{Real: states[1].Real, Enabled: new(true)}}}
	refuse = true
	_, err = publisher.UpdateRealServerState(ctx, state)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.True(t, proto.Equal(initial, read()))
	refuse = false
	enabled, err := publisher.UpdateRealServerState(ctx, state)
	require.NoError(t, err)
	require.NotEqual(t, state.GetExpectedToken(), enabled.GetAccepted().GetToken())
	states[1].AdminEnabled = new(true)
	unknown := inventory()
	require.Nil(t, unknown.ActiveReals)
	require.Nil(t, unknown.VipStatus[0].Ready)
	require.Nil(t, unknown.ReadyVips)
	var reason string
	for _, gap := range unknown.Unavailable {
		if gap.Field == "active_reals" {
			reason = gap.Reason
		}
	}
	require.Equal(t, "health unavailable", reason)
	_, err = publisher.ListReals(ctx, continuation)
	require.Equal(t, codes.Aborted, status.Code(err))
	_, err = publisher.UpdateRealServerState(ctx, state)
	require.Equal(t, codes.Aborted, status.Code(err))
	state.ExpectedToken = enabled.GetAccepted().GetToken()
	before, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	replay, err := publisher.UpdateRealServerState(ctx, state)
	require.NoError(t, err)
	require.True(t, proto.Equal(enabled.GetAccepted(), replay.GetAccepted()))
	after, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	require.Equal(t, before, after)
	publisher = attach()
	_, err = publisher.UpdateRealServerState(ctx, state)
	require.Equal(t, codes.Aborted, status.Code(err))
	state.ExpectedToken = read().GetAccepted().GetToken()
	weighted, err := publisher.UpdateRealServerWeight(ctx, &pb.UpdateRealServerWeightRequest{Name: name, ExpectedToken: state.ExpectedToken, Targets: []*pb.SetWeight{{Real: states[0].Real, Weight: new(uint32(17))}}})
	require.NoError(t, err)
	require.Equal(t, created.GetAccepted().GetIncarnation(), weighted.GetAccepted().GetIncarnation())
	current := read()
	require.True(t, proto.Equal(weighted.GetAccepted(), current.GetAccepted()))
	descriptor, _, states, err = pb.DecodeVirtualServiceExport(current.GetChunk())
	require.NoError(t, err)
	require.True(t, proto.Equal(materialized, descriptor))
	require.False(t, *states[0].AdminEnabled)
	require.True(t, *states[1].AdminEnabled)
	require.Equal(t, uint32(17), states[0].ConfiguredWeight)
	require.Equal(t, uint32(1), states[1].ConfiguredWeight)
	require.Same(t, original, lookupTable())
	getModule := func() *pb.SnapshotPage {
		result, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
		require.NoError(t, err)
		return result.GetPage()
	}
	expected, err := pb.EncodeModuleConfigExport(config)
	require.NoError(t, err)
	require.Equal(t, expected, getModule().GetChunk())
	update := &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: module.GetAccepted().GetToken()}
	_, err = publisher.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	recovered := getModule().GetAccepted()
	t.Run("accepted snapshots during worker adoption", func(t *testing.T) {
		worker := dataplane.Instance().Dp.Workers.Get().Get()
		installed := worker.ConfigGenEctx.Load()
		worker.ConfigGenEctx.Store(nil)
		defer worker.ConfigGenEctx.Store(installed)
		observed, err := publisher.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: name})
		require.NoError(t, err)
		require.Equal(t, pb.Adoption_ADOPTION_PENDING, observed.GetPage().GetAdoption())
		groups, err := publisher.ListServices(ctx, &pb.ListServicesRequest{Module: moduleRef})
		require.NoError(t, err)
		services, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Module: moduleRef})
		require.NoError(t, err)
		modules, err := publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{Module: moduleRef})
		require.NoError(t, err)
		for _, page := range []*pb.InventoryPage{groups.Page, services.Page, modules.Page} {
			require.Len(t, page.Members, 1)
			require.Nil(t, page.Members[0].Observations)
		}
		inventory, err := publisher.ListServices(ctx, &pb.ListServicesRequest{Module: moduleRef, Include: []pb.Include{pb.Include_INCLUDE_READINESS, pb.Include_INCLUDE_ANNOUNCEMENT}})
		require.NoError(t, err)
		require.Len(t, inventory.Page.Members, 1)
		member := inventory.Page.Members[0]
		require.True(t, proto.Equal(member.Module, moduleRef))
		evidence := member.Observations
		require.Equal(t, pb.PolicyState_POLICY_STATE_UNKNOWN, evidence.Policy)
		require.Equal(t, pb.Adoption_ADOPTION_PENDING, evidence.Adoption)
		require.Equal(t, observed.Page.TargetPublication, evidence.Generation)
		require.NotNil(t, evidence.ObservedAtMs)
		require.Len(t, evidence.VipStatus, 1)
		vip := evidence.VipStatus[0]
		require.NotEmpty(t, vip.ReadinessReasons)
		require.Equal(t, new(false), vip.Ready)
		require.Equal(t, new(uint32(0)), evidence.ReadyVips)
		require.Nil(t, vip.Announced)
		require.Nil(t, vip.HandoffAtMs)
		require.NotEmpty(t, vip.AnnouncementUnavailableReason)
		require.Nil(t, evidence.AnnouncedVips)
		stored, err := publisher.GetService(ctx, &pb.GetServiceRequest{Name: name})
		require.NoError(t, err)
		require.Equal(t, observed.Page.AcceptedToken, stored.Page.Accepted.Token)
		virtual, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		require.True(t, proto.Equal(current, virtual.Page))
		bindings, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: config.Name})
		require.NoError(t, err)
		require.True(t, proto.Equal(recovered, bindings.Page.Accepted))
		require.Equal(t, expected, bindings.Page.Chunk)
		_, err = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: recovered.Token})
		require.Equal(t, codes.Unavailable, status.Code(err))
	})
	update.ExpectedToken = recovered.GetToken()
	equal, err := publisher.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	require.True(t, proto.Equal(recovered, equal.GetAccepted()))
	config.Metadata = new("second")
	changed, err := publisher.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	require.NotEqual(t, update.GetExpectedToken(), changed.GetAccepted().GetToken())
	_, err = publisher.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	update.ExpectedToken = changed.GetAccepted().GetToken()
	removeParent := &pb.DeleteServiceRequest{Name: name, ExpectedToken: parent.GetAccepted().GetToken()}
	_, err = publisher.DeleteService(ctx, removeParent)
	require.Equal(t, codes.Aborted, status.Code(err))
	group, err := publisher.GetService(ctx, &pb.GetServiceRequest{Name: name})
	require.NoError(t, err)
	removeParent.ExpectedToken = group.GetPage().GetAccepted().GetToken()
	_, err = publisher.DeleteService(ctx, removeParent)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	remove := &pb.DeleteVirtualServiceRequest{Name: name, ExpectedToken: created.GetAccepted().GetToken()}
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.Aborted, status.Code(err))
	remove.ExpectedToken = weighted.GetAccepted().GetToken()
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	config.Bindings = &pb.BindingList{}
	unlinked, err := publisher.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	expected, err = pb.EncodeModuleConfigExport(config)
	require.NoError(t, err)
	require.Equal(t, expected, getModule().GetChunk())
	require.Same(t, original, lookupTable())
	_, err = publisher.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: "test", ExpectedToken: unlinked.GetAccepted().GetToken()})
	require.NoError(t, err)
	refuse = true
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Same(t, original, lookupTable())
	require.True(t, proto.Equal(current, read()))
	refuse = false
	held, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer held.Release()
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.NoError(t, err)
	latest, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer latest.Release()
	require.Len(t, latest.Objects(), 1)
	require.Len(t, held.Objects(), 3)
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.NotFound, status.Code(err))
	service.MaxSessionSlots = new(uint32(1024))
	reborn, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE), InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	require.NotEqual(t, created.GetAccepted().GetIncarnation(), reborn.GetAccepted().GetIncarnation())
	require.NotSame(t, original, lookupTable())
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.Aborted, status.Code(err))
	remove.ExpectedToken = checkRealContinuity(t, publisher, read())
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.NoError(t, err)
	_, err = publisher.DeleteService(ctx, removeParent)
	require.NoError(t, err)
}

// checkRealContinuity uses two keys that differ only by port presence.
func checkRealContinuity(t *testing.T, publisher *l3b.ModulePublisher, initial *pb.SnapshotPage) []byte {
	t.Helper()
	ctx := t.Context()
	service, _, states, err := pb.DecodeVirtualServiceExport(initial.GetChunk())
	require.NoError(t, err)
	require.Len(t, states, 2)
	portZero := states[1].Real
	require.NotNil(t, portZero.GetKey().Port)
	require.Zero(t, portZero.GetKey().GetPort())
	change := &pb.UpdateRealServerStateRequest{
		Name: service.Name, ExpectedToken: initial.GetAccepted().GetToken(),
		Targets: []*pb.SetState{{Real: portZero, Enabled: new(true)}},
	}
	enabled, err := publisher.UpdateRealServerState(ctx, change)
	require.NoError(t, err)
	weighted, err := publisher.UpdateRealServerWeight(ctx, &pb.UpdateRealServerWeightRequest{
		Name: service.Name, ExpectedToken: enabled.GetAccepted().GetToken(),
		Targets: []*pb.SetWeight{{Real: portZero, Weight: new(uint32(7))}},
	})
	require.NoError(t, err)
	update := &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: weighted.GetAccepted().GetToken()}
	replace := func() []pb.AcceptedRealState {
		result, err := publisher.UpdateVirtualService(ctx, update)
		require.NoError(t, err)
		require.NotEqual(t, update.ExpectedToken, result.GetAccepted().GetToken())
		update.ExpectedToken = result.GetAccepted().GetToken()
		response, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name})
		require.NoError(t, err)
		stored, _, records, err := pb.DecodeVirtualServiceExport(response.GetPage().GetChunk())
		require.NoError(t, err)
		require.True(t, proto.Equal(service, stored))
		require.Len(t, records, len(service.Reals.Members))
		return records
	}
	withPort, withoutPort := service.Reals.Members[0], service.Reals.Members[1]
	service.Reals.Members = []*pb.Real{withoutPort, withPort}
	reordered := replace()
	require.True(t, proto.Equal(states[0].Real, reordered[0].Real))
	require.False(t, *reordered[0].AdminEnabled)
	require.True(t, proto.Equal(portZero, reordered[1].Real))
	require.True(t, *reordered[1].AdminEnabled)
	require.Equal(t, uint32(7), reordered[1].ConfiguredWeight)
	service.Reals.Members = []*pb.Real{withoutPort}
	require.True(t, proto.Equal(states[0].Real, replace()[0].Real))
	service.Reals.Members = []*pb.Real{withPort, withoutPort}
	returned := replace()
	require.True(t, proto.Equal(states[0].Real, returned[0].Real))
	require.NotEqual(t, portZero.GetIncarnation(), returned[1].Real.GetIncarnation())
	require.False(t, *returned[1].AdminEnabled)
	require.Equal(t, uint32(1), returned[1].ConfiguredWeight)
	change.ExpectedToken = update.ExpectedToken
	_, err = publisher.UpdateRealServerState(ctx, change)
	require.Equal(t, codes.Aborted, status.Code(err))
	return update.ExpectedToken
}

// Test_ModulePublisher_InventoryContinuation verifies that membership changes
// invalidate subsequent reads without confusing object kinds or casing.
func Test_ModulePublisher_InventoryContinuation(t *testing.T) {
	dataplane := nativeDataplane(t)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	owner, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	ctx := t.Context()
	create := func(name string) {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: name})
		require.NoError(t, err)
		_, err = publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: grant.GetPermit()})
		require.NoError(t, err)
	}
	create("service")
	create("Service")
	first, err := publisher.ListServices(ctx, &pb.ListServicesRequest{Limit: 1})
	require.NoError(t, err)
	require.Len(t, first.GetPage().GetMembers(), 1)
	require.Equal(t, "Service", first.GetPage().GetMembers()[0].GetName())
	cursor := first.GetPage().GetEnd().GetNextCursor()
	require.NotEmpty(t, cursor)
	_, err = publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{Cursor: cursor})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	for idx := range cursor {
		damaged := append([]byte(nil), cursor...)
		damaged[idx] ^= 1
		_, err = publisher.ListServices(ctx, &pb.ListServicesRequest{Cursor: damaged})
		require.Equal(t, codes.InvalidArgument, status.Code(err), "byte %d", idx)
	}
	second, err := publisher.ListServices(ctx, &pb.ListServicesRequest{Cursor: cursor})
	require.NoError(t, err)
	require.True(t, second.GetPage().GetEnd().GetComplete())
	require.Len(t, second.GetPage().GetMembers(), 1)
	require.Equal(t, "service", second.GetPage().GetMembers()[0].GetName())
	create("another")
	_, err = publisher.ListServices(ctx, &pb.ListServicesRequest{Cursor: cursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	temporary, err := publisher.GetService(ctx, &pb.GetServiceRequest{Name: "another"})
	require.NoError(t, err)
	_, err = publisher.DeleteService(ctx, &pb.DeleteServiceRequest{Name: "another", ExpectedToken: temporary.Page.Accepted.Token})
	require.NoError(t, err)
	_, err = publisher.ListServices(ctx, &pb.ListServicesRequest{Cursor: cursor})
	require.Equal(t, codes.Aborted, status.Code(err), "restoring the same names must not revive the cursor")
}

// Test_ModulePublisher_InventoryByParent verifies that only committed membership
// changes expire the affected cursors. A new owner retains identities, not cursors.
func Test_ModulePublisher_InventoryByParent(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	var check func() error
	publisher := l3b.NewModulePublisher(owner, delivery, cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		if check != nil {
			return check()
		}
		return nil
	}))
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent := func(name string) *pb.ObjectRef {
		t.Helper()
		created, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: permit(pb.Kind_KIND_SERVICE, name)})
		require.NoError(t, err)
		return &pb.ObjectRef{Name: name, Incarnation: created.Accepted.Incarnation}
	}
	left, right := parent("Group"), parent("group")
	t.Run("duplicate retained parent identity", func(t *testing.T) {
		generation, err := instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
		entries := generation.Objects()
		require.Len(t, entries, 2)
		first := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(entries[0].Type, entries[0].Name)))
		second := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(entries[1].Type, entries[1].Name)))
		saved := second.Incarnation
		defer func() { second.Incarnation = saved }()
		second.Incarnation = first.Incarnation
		recovered := l3b.NewModulePublisher(owner, delivery)
		response, err := recovered.ListServices(ctx, &pb.ListServicesRequest{})
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Nil(t, response)
	})
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	request := func(group *pb.ObjectRef, name string, address byte) *pb.CreateVirtualServiceRequest {
		t.Helper()
		service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
		require.NoError(t, err)
		service.Name, service.Parent = name, group
		service.Key.Vip = []byte{192, 0, 2, address}
		service.MaxSessionSlots = new(uint32(1024))
		return &pb.CreateVirtualServiceRequest{
			Vs:                  service,
			Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE, name),
			InitialSessionSlots: new(uint32(64)),
		}
	}
	members := map[string]*pb.InventoryRow{}
	create := func(candidate *pb.CreateVirtualServiceRequest) []byte {
		t.Helper()
		created, err := publisher.CreateVirtualService(ctx, candidate)
		require.NoError(t, err)
		name := candidate.Vs.Name
		members[name] = &pb.InventoryRow{
			Name: name, Incarnation: created.Accepted.Incarnation,
			Service: proto.CloneOf(candidate.Vs.Parent), AcceptedToken: created.Accepted.Token,
		}
		return created.Accepted.Token
	}
	create(request(right, "b", 2))
	siblingVS := request(left, "a", 3)
	siblingVS.Vs.Key.Port = new(uint32(81))
	siblingVS.Vs.Key.Protocol = pb.Transport_TRANSPORT_TCP.Enum()
	create(siblingVS)
	create(request(right, "B", 4))
	first := request(left, "A", 3)
	first.Vs.Key.Port = new(uint32(80))
	token := create(first)
	page := func(group *pb.ObjectRef, cursor []byte, limit uint32, names ...string) []byte {
		t.Helper()
		response, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: group, Cursor: cursor, Limit: limit})
		require.NoError(t, err)
		got := response.GetPage()
		require.NotNil(t, got)
		require.True(t, proto.Equal(&pb.ListScope{Service: group}, got.Scope))
		require.Len(t, got.Members, len(names))
		for idx, name := range names {
			require.True(t, proto.Equal(members[name], got.Members[idx]), "want %v, got %v", members[name], got.Members[idx])
		}
		require.Equal(t, limit == 0, got.End.Complete)
		require.Equal(t, got.End.Complete, len(got.End.NextCursor) == 0)
		return got.End.NextCursor
	}
	reject := func(group *pb.ObjectRef, cursor []byte, code codes.Code) {
		t.Helper()
		response, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: group, Cursor: cursor})
		require.Equal(t, code, status.Code(err))
		require.Nil(t, response)
	}
	all := page(nil, nil, 1, "A")
	leftCursor := page(left, nil, 1, "A")
	rightCursor := page(right, nil, 1, "B")
	reject(right, leftCursor, codes.Aborted)
	reject(nil, leftCursor, codes.Aborted)
	reject(left, all, codes.Aborted)
	reject(&pb.ObjectRef{Name: left.Name}, nil, codes.InvalidArgument)
	reject(&pb.ObjectRef{Name: "missing", Incarnation: left.Incarnation}, nil, codes.NotFound)
	reject(&pb.ObjectRef{Name: left.Name, Incarnation: right.Incarnation}, nil, codes.Aborted)
	reject(left, make([]byte, 1025), codes.InvalidArgument)
	response, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: left, Limit: 1001})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, response)

	projected := &pb.ListRealsRequest{Scope: &pb.ListScope{Service: left}, Limit: 1, Include: []pb.Include{pb.Include_INCLUDE_CONFIGURATION}}
	initial, err := publisher.ListReals(ctx, projected)
	require.NoError(t, err)
	projected.Cursor = initial.End.NextCursor
	require.NotEmpty(t, projected.Cursor)
	first.Vs.Metadata = new("updated")
	replacing, resume := make(chan struct{}), make(chan struct{})
	check = func() error {
		close(replacing)
		<-resume
		return nil
	}
	var updated *pb.UpdateVirtualServiceResponse
	replaced := make(chan error, 1)
	go func() {
		var updateErr error
		updated, updateErr = publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: first.Vs, ExpectedToken: token})
		replaced <- updateErr
	}()
	select {
	case err := <-replaced:
		t.Fatalf("replacement returned before publication: %v", err)
	case <-replacing:
	}
	during, err := publisher.ListReals(ctx, projected)
	close(resume)
	require.NoError(t, <-replaced)
	check = nil
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, during)
	_, err = publisher.ListReals(ctx, projected)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.NotEqual(t, token, updated.Accepted.Token)
	members[first.Vs.Name].AcceptedToken = updated.Accepted.Token
	page(left, leftCursor, 0, "a")
	page(nil, all, 0, "B", "a", "b")

	// Hold the writer at the publication boundary until the reader's budget expires.
	candidate := request(left, "C", 5)
	entered, release := make(chan struct{}), make(chan struct{})
	refused := status.Error(codes.Unavailable, "publication refused")
	check = func() error {
		close(entered)
		<-release
		return refused
	}
	finished := make(chan error, 1)
	go func() {
		_, err := publisher.CreateVirtualService(ctx, candidate)
		finished <- err
	}()
	select {
	case err := <-finished:
		t.Fatalf("creation returned before publication: %v", err)
	case <-entered:
	}
	response, err = publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: left, Cursor: leftCursor})
	close(release)
	require.Equal(t, codes.Unavailable, status.Code(<-finished))
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, response)
	page(left, leftCursor, 0, "a")
	page(nil, all, 0, "B", "a", "b")
	check = nil
	remove := &pb.DeleteVirtualServiceRequest{Name: "C", ExpectedToken: create(candidate)}
	reject(nil, all, codes.Aborted)
	reject(left, leftCursor, codes.Aborted)
	page(right, rightCursor, 0, "b")
	withChild := page(left, nil, 1, "A")
	withAll := page(nil, nil, 2, "A", "B")
	check = func() error { return refused }
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.Unavailable, status.Code(err))
	page(left, withChild, 0, "C", "a")
	page(nil, withAll, 0, "C", "a", "b")
	check = nil
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.NoError(t, err)
	delete(members, remove.Name)
	for _, stale := range [][]byte{leftCursor, withChild} {
		reject(left, stale, codes.Aborted)
	}
	for _, stale := range [][]byte{all, withAll} {
		reject(nil, stale, codes.Aborted)
	}
	page(right, rightCursor, 0, "b")

	all = page(nil, nil, 1, "A")
	leftCursor = page(left, nil, 1, "A")
	successor, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	reject(nil, nil, codes.Unavailable)
	reject(left, leftCursor, codes.Unavailable)
	publisher = l3b.NewModulePublisher(successor, delivery)
	reject(nil, all, codes.Aborted)
	reject(left, leftCursor, codes.Aborted)
	reject(right, rightCursor, codes.Aborted)
	for name, member := range members {
		current, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		require.NotEqual(t, member.AcceptedToken, current.Page.Accepted.Token)
		member.AcceptedToken = current.Page.Accepted.Token
	}
	page(nil, nil, 0, "A", "B", "a", "b")
	page(left, nil, 0, "A", "a")
	page(right, nil, 0, "B", "b")
	link := func(name string) *pb.ObjectRef {
		return &pb.ObjectRef{Name: name, Incarnation: members[name].Incarnation}
	}
	bind := func(name string, targets ...*pb.ObjectRef) (*pb.CreateModuleConfigResponse, error) {
		return publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: name, Bindings: &pb.BindingList{Members: targets}}, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, name)})
	}
	unowned, err := publisher.ListReals(ctx, &pb.ListRealsRequest{Scope: &pb.ListScope{Vs: link("A")}, Include: []pb.Include{pb.Include_INCLUDE_READINESS}})
	require.NoError(t, err)
	require.Len(t, unowned.Rows, 2)
	for _, row := range unowned.Rows {
		require.Nil(t, row.Hierarchy.Module)
		require.Equal(t, pb.PolicyState_POLICY_STATE_UNKNOWN, row.Observations.Policy)
		reasons := map[string]string{}
		for _, gap := range row.Observations.Unavailable {
			if gap.Projection == pb.Include_INCLUDE_READINESS {
				reasons[gap.Field] = gap.Reason
			}
		}
		require.Equal(t, "ACL policy not reported", reasons["policy"])
		require.Equal(t, "service is unowned", reasons["hierarchy.module"])
	}
	module, err := bind("edge", link("A"))
	require.NoError(t, err)
	moduleRef := &pb.ObjectRef{Name: "edge", Incarnation: module.Accepted.Incarnation}
	before, err := instance.PublishedGeneration()
	require.NoError(t, err)
	_, err = bind("competing", link("a"))
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	after, err := instance.PublishedGeneration()
	require.NoError(t, err)
	require.Equal(t, before, after)
	partial, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Module: moduleRef})
	require.NoError(t, err)
	require.Len(t, partial.Page.Members, 1)
	require.Equal(t, "A", partial.Page.Members[0].Name)
	allVS, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: left, Include: []pb.Include{pb.Include_INCLUDE_CONFIGURATION}})
	require.NoError(t, err)
	require.Len(t, allVS.Page.Members, 2)
	require.True(t, proto.Equal(moduleRef, allVS.Page.Members[0].Module))
	require.Nil(t, allVS.Page.Members[1].Module)
	require.Equal(t, "module", allVS.Page.Members[1].Observations.Unavailable[0].Field)
	include := []pb.Include{pb.Include_INCLUDE_CONFIGURATION, pb.Include_INCLUDE_RUNTIME}
	for range 2 {
		sibling, err := publisher.ListReals(ctx, &pb.ListRealsRequest{Scope: &pb.ListScope{Vs: link("a")}, Include: include})
		require.NoError(t, err)
		require.Len(t, sibling.Rows, 2)
		require.Nil(t, sibling.Rows[0].Hierarchy.Module)
		gap := sibling.Rows[0].Observations.Unavailable[0]
		require.Equal(t, "hierarchy.module", gap.Field)
		require.Equal(t, pb.Include_INCLUDE_CONFIGURATION, gap.Projection)
		include[0], include[1] = include[1], include[0]
	}
	targetScope := &pb.ListScope{Module: moduleRef, Vs: link("a")}
	_, err = publisher.ListReals(ctx, &pb.ListRealsRequest{Scope: targetScope})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	edge := &pb.ModuleConfig{Name: "edge", Metadata: new("primary"), Bindings: &pb.BindingList{Members: []*pb.ObjectRef{link("A"), link("a")}}}
	attached, err := publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: edge, ExpectedToken: module.Accepted.Token})
	require.NoError(t, err)
	bound, err := publisher.ListReals(ctx, &pb.ListRealsRequest{Scope: targetScope, Include: []pb.Include{pb.Include_INCLUDE_CONFIGURATION}})
	require.NoError(t, err)
	require.Len(t, bound.Rows, 2)
	require.True(t, proto.Equal(moduleRef, bound.Rows[0].Hierarchy.Module))
	require.True(t, proto.Equal(siblingVS.Vs.Key, bound.Rows[0].VsKey))
	configs, err := publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{Module: moduleRef, Include: []pb.Include{pb.Include_INCLUDE_CONFIGURATION}})
	require.NoError(t, err)
	require.Len(t, configs.Page.Members, 1)
	desc := configs.Page.Members[0].Configuration.GetModule()
	require.Equal(t, "primary", desc.GetMetadata())
	require.Len(t, desc.Services, 1)
	require.True(t, proto.Equal(left, desc.Services[0]))
	groups, err := publisher.ListServices(ctx, &pb.ListServicesRequest{Module: moduleRef, Include: []pb.Include{pb.Include_INCLUDE_READINESS}})
	require.NoError(t, err)
	require.Len(t, groups.Page.Members, 1)
	require.Equal(t, left.Incarnation, groups.Page.Members[0].Incarnation)
	require.EqualValues(t, 2, groups.Page.Members[0].Observations.GetVirtualServices())
	_, err = publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Module: moduleRef, Parent: right})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	reals, err := publisher.ListReals(ctx, &pb.ListRealsRequest{Scope: &pb.ListScope{Module: moduleRef}, Limit: 3})
	require.NoError(t, err)
	require.Len(t, reals.Rows, 3)
	require.Equal(t, "A", reals.Rows[0].Hierarchy.Vs.Name)
	require.Equal(t, "a", reals.Rows[2].Hierarchy.Vs.Name)
	require.NotEmpty(t, reals.End.NextCursor)
	for _, idx := range []int{0, 2} {
		row := reals.Rows[idx]
		_, err = publisher.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: row.Hierarchy.Vs.Name, ExpectedToken: row.AcceptedVs.Token,
			Targets: []*pb.SetState{{Real: row.Real, Enabled: new(true)}},
		})
		require.NoError(t, err)
		shared, err := publisher.ListServices(ctx, &pb.ListServicesRequest{Module: moduleRef, Include: []pb.Include{pb.Include_INCLUDE_READINESS}})
		require.NoError(t, err)
		evidence := shared.Page.Members[0].Observations
		require.Len(t, evidence.VipStatus, 1)
		if idx == 0 {
			require.Equal(t, new(false), evidence.VipStatus[0].Ready)
			require.Equal(t, new(uint32(0)), evidence.ReadyVips)
		} else {
			require.Nil(t, evidence.VipStatus[0].Ready)
			require.Nil(t, evidence.ReadyVips)
		}
	}
	restarted := l3b.NewModulePublisher(successor, delivery)
	_, err = restarted.ListReals(ctx, &pb.ListRealsRequest{Scope: reals.Scope, Cursor: reals.End.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	recovered, err := restarted.ListServices(ctx, &pb.ListServicesRequest{Module: moduleRef})
	require.NoError(t, err)
	require.Len(t, recovered.Page.Members, 1)
	require.True(t, proto.Equal(moduleRef, recovered.Page.Members[0].Module))
	require.Equal(t, left.Incarnation, recovered.Page.Members[0].Incarnation)

	scoped := &pb.ListRealsRequest{Scope: &pb.ListScope{Module: moduleRef, Service: left}, Limit: 1}
	start, err := publisher.ListReals(ctx, scoped)
	require.NoError(t, err)
	scoped.Cursor = start.End.NextCursor
	require.NotEmpty(t, scoped.Cursor)
	targeted := &pb.ListRealsRequest{Scope: &pb.ListScope{Vs: link("A")}, Limit: 1}
	firstTarget, err := publisher.ListReals(ctx, targeted)
	require.NoError(t, err)
	targeted.Cursor = firstTarget.End.NextCursor
	require.NotEmpty(t, targeted.Cursor)
	edge.Bindings.Members = append(edge.Bindings.Members, link("B"))
	expanded, err := publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: edge, ExpectedToken: attached.Accepted.Token})
	require.NoError(t, err)
	_, err = publisher.ListReals(ctx, scoped)
	require.NoError(t, err)
	announcements := &pb.ListServicesRequest{Module: moduleRef, Limit: 1, Include: []pb.Include{pb.Include_INCLUDE_ANNOUNCEMENT}}
	announcement, err := publisher.ListServices(ctx, announcements)
	require.NoError(t, err)
	announcements.Cursor = announcement.Page.End.NextCursor
	require.NotEmpty(t, announcements.Cursor)
	_, err = bind("before")
	require.NoError(t, err)
	moduleCursor := func(include ...pb.Include) *pb.ListModuleConfigsRequest {
		t.Helper()
		request := &pb.ListModuleConfigsRequest{Limit: 1, Include: include}
		page, err := publisher.ListModuleConfigs(ctx, request)
		require.NoError(t, err)
		require.Len(t, page.Page.Members, 1)
		require.Equal(t, "before", page.Page.Members[0].Name)
		request.Cursor = page.Page.End.NextCursor
		require.NotEmpty(t, request.Cursor)
		return request
	}
	identity := moduleCursor()
	configuration := moduleCursor(pb.Include_INCLUDE_CONFIGURATION)
	runtimeCursor := moduleCursor(pb.Include_INCLUDE_RUNTIME)
	announcementCursor := moduleCursor(pb.Include_INCLUDE_ANNOUNCEMENT)
	edge.Metadata = new("secondary")
	renamed, err := publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: edge, ExpectedToken: expanded.Accepted.Token})
	require.NoError(t, err)
	for _, cursor := range []*pb.ListModuleConfigsRequest{configuration, runtimeCursor, announcementCursor} {
		_, err = publisher.ListModuleConfigs(ctx, cursor)
		require.Equal(t, codes.Aborted, status.Code(err))
	}
	continued, err := publisher.ListModuleConfigs(ctx, identity)
	require.NoError(t, err)
	require.Len(t, continued.Page.Members, 1)
	require.Equal(t, edge.Name, continued.Page.Members[0].Name)
	require.Equal(t, renamed.Accepted.Token, continued.Page.Members[0].AcceptedToken)
	_, err = publisher.ListServices(ctx, announcements)
	require.NoError(t, err)
	_, err = publisher.ListReals(ctx, targeted)
	require.NoError(t, err)
	snapshot, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: "B"})
	require.NoError(t, err)
	change, _, _, err := pb.DecodeVirtualServiceExport(snapshot.Page.Chunk)
	require.NoError(t, err)
	change.Metadata = new("changed")
	_, err = publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: change, ExpectedToken: members["B"].AcceptedToken})
	require.NoError(t, err)
	_, err = publisher.ListReals(ctx, scoped)
	require.NoError(t, err)
	_, err = publisher.ListServices(ctx, announcements)
	require.Equal(t, codes.Aborted, status.Code(err))
	edge.Bindings.Members = edge.Bindings.Members[1:]
	reduced, err := publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: edge, ExpectedToken: renamed.Accepted.Token})
	require.NoError(t, err)
	for _, request := range []*pb.ListRealsRequest{scoped, targeted} {
		_, err = publisher.ListReals(ctx, request)
		require.Equal(t, codes.Aborted, status.Code(err))
	}
	edge.Bindings.Members = edge.Bindings.Members[1:]
	_, err = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: edge, ExpectedToken: reduced.Accepted.Token})
	require.NoError(t, err)
	transferred, err := bind("competing", link("a"))
	require.NoError(t, err)
	nextOwner := &pb.ObjectRef{Name: "competing", Incarnation: transferred.Accepted.Incarnation}
	services, err := publisher.ListServices(ctx, &pb.ListServicesRequest{Module: nextOwner})
	require.NoError(t, err)
	require.Len(t, services.Page.Members, 1)
	require.Equal(t, left.Incarnation, services.Page.Members[0].Incarnation)
	require.True(t, proto.Equal(nextOwner, services.Page.Members[0].Module))
	moved, err := publisher.ListReals(ctx, &pb.ListRealsRequest{Scope: &pb.ListScope{Vs: link("a")}})
	require.NoError(t, err)
	require.True(t, proto.Equal(nextOwner, moved.Rows[0].Hierarchy.Module))

	t.Run("ambiguous legacy ownership", func(t *testing.T) {
		generation, err := instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
		edgeLink := generation.LookupModule("l3b", edge.Name).Objects.Get()
		original := edgeLink.Name
		defer func() { edgeLink.Name = original }()
		edgeLink.Name = generation.LookupModule("l3b", nextOwner.Name).Objects.Get().Name
		legacy := l3b.NewServiceV2(l3b.NewModulePublisher(successor, delivery))
		request := &pb.ListServicesRequest{Module: moduleRef}
		plain, err := legacy.ListServices(ctx, request)
		require.NoError(t, err)
		require.Len(t, plain.Page.Members, 1)
		require.True(t, proto.Equal(moduleRef, plain.Page.Members[0].Module))
		require.Nil(t, plain.Page.Members[0].Observations)
		request.Include = []pb.Include{pb.Include_INCLUDE_CONFIGURATION}
		projected, err := legacy.ListServices(ctx, request)
		require.NoError(t, err)
		require.Len(t, projected.Page.Members, 1)
		row := projected.Page.Members[0]
		require.Equal(t, left.Incarnation, row.Incarnation)
		require.Nil(t, row.Module)
		require.Len(t, row.Observations.Unavailable, 1)
		gap := row.Observations.Unavailable[0]
		require.Equal(t, "module", gap.Field)
		require.Equal(t, "ambiguous service ownership", gap.Reason)
	})
}

// Test_ModulePublisher_InventoryRecoveryGate verifies that an incomplete
// retained identity blocks reads and grants before any lookup can report absence.
func Test_ModulePublisher_InventoryRecoveryGate(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "parent"})
	require.NoError(t, err)
	_, err = publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: grant.Permit})
	require.NoError(t, err)
	successor, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	entries := generation.Objects()
	require.Len(t, entries, 1)
	entry := entries[0]
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
	saved := record.Incarnation
	defer func() { record.Incarnation = saved }()
	record.Incarnation = [32]byte{}
	publisher = l3b.NewModulePublisher(successor, delivery)
	missing := &pb.ObjectRef{Name: "missing", Incarnation: saved[:]}
	for _, tc := range []struct {
		name    string
		request *pb.ListVirtualServicesRequest
	}{
		{"all", &pb.ListVirtualServicesRequest{}},
		{"missing parent", &pb.ListVirtualServicesRequest{Parent: missing}},
		{"invalid limit", &pb.ListVirtualServicesRequest{Limit: 1001}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := publisher.ListVirtualServices(ctx, tc.request)
			require.Nil(t, response)
			require.Equal(t, codes.Unavailable, status.Code(err))
		})
	}
	t.Run("read", func(t *testing.T) {
		response, err := publisher.GetService(ctx, &pb.GetServiceRequest{Name: missing.Name})
		require.Nil(t, response)
		require.Equal(t, codes.Unavailable, status.Code(err))
	})
	t.Run("grant", func(t *testing.T) {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: missing.Name})
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Nil(t, grant)
	})
}
