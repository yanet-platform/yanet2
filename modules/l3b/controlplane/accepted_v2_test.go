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
	state := &pb.UpdateRealServerStateRequest{Name: name, ExpectedToken: initial.GetAccepted().GetToken(), Targets: []*pb.SetState{{Real: states[1].Real, Enabled: new(true)}}}
	refuse = true
	_, err = publisher.UpdateRealServerState(ctx, state)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.True(t, proto.Equal(initial, read()))
	refuse = false
	enabled, err := publisher.UpdateRealServerState(ctx, state)
	require.NoError(t, err)
	require.NotEqual(t, state.GetExpectedToken(), enabled.GetAccepted().GetToken())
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
	create(request(left, "a", 1))
	create(request(right, "B", 4))
	first := request(left, "A", 3)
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

	first.Vs.Metadata = new("updated")
	updated, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: first.Vs, ExpectedToken: token})
	require.NoError(t, err)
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
