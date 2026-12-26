package l3b_test

import (
	"context"
	"encoding/binary"
	"hash/crc32"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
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
		permit, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return permit.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: prepare(pb.KindService)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Name = name
	service.Parent = &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation}
	service.MaxSessionSlots = new(uint32(1024))
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{Vs: service, Permit: prepare(pb.KindVirtualService), InitialSessionSlots: new(uint32(64))})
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
	request := &pb.ResizeVirtualServiceSessionsRequestT{Name: name, ExpectedToken: created.Accepted.Token, NewSlots: new(uint32(128))}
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
	draining, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
	require.NoError(t, err)
	require.Equal(t, pb.CleanupPhaseExpiry, draining.Page.VsState.Cleanup.Phase)
	require.Equal(t, draining.Page.VsState.Publication, draining.Page.VsState.Cleanup.Provenance)
	require.Eventually(t, func() bool {
		now, err := objectshm.MonotonicMillis()
		return err == nil && now >= old.Counters(1)[0].MaxDeadline
	}, 2*time.Second, 10*time.Millisecond)
	refuse = true
	require.Error(t, publisher.ReclaimSessions(ctx))
	require.Same(t, old, front.Next.Load())
	require.Nil(t, table.Table.Stale.Load())
	expired, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
	require.NoError(t, err)
	require.Equal(t, pb.AvailabilityUnavailable, expired.Page.VsState.Cleanup.Availability)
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
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	baseline := owner.FreeSize()
	publisher, inventoryStore := l3b.NewStandalonePublisher(owner, delivery)
	ctx := t.Context()
	const name = "retirement"
	prepare := func(kind pb.Kind) []byte {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: prepare(pb.KindService)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Name = name
	service.Parent = &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation}
	service.MaxSessionSlots = new(uint32(1024))
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
		Vs: service, Permit: prepare(pb.KindVirtualService), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	original, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: name})
	require.NoError(t, err)
	reader, err := instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	service.Metadata = "next"
	updated, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequestT{
		Vs: service, ExpectedToken: created.Accepted.Token,
	})
	require.NoError(t, err)
	retiredupdated, err := publisher.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: name, ExpectedToken: updated.Accepted.Token})
	require.NoError(t, err)
	_, err = publisher.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequestT{Name: name, ExpectedToken: retiredupdated.Accepted.Token})
	require.NoError(t, err)
	var found bool
	for _, entry := range reader.Objects() {
		if entry.Type != "l3b_virtual_service" || !strings.HasPrefix(entry.Name, "vs-") {
			continue
		}
		found = true
		object := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(reader.LookupObject(entry.Type, entry.Name)))
		body, ok := inventoryStore.Bodies.Load(&object.CpObject.Entity)
		require.True(t, ok)
		require.Equal(t, original.Page.Chunk, body)
		table := object.VirtualService.SessionTable.Get()
		require.Same(t, reader.LookupObject("l3b_session_table", entry.Name), &table.CpObject)
		require.Equal(t, uint32(64), table.Table.Head.Load().IndexSize)
	}
	require.True(t, found)
	pinned := &pb.GetVirtualServiceStatusRequestT{Name: name, Incarnation: updated.Accepted.Incarnation}
	checkCleanup := func(phase pb.CleanupPhase) {
		t.Helper()
		response, err := publisher.GetVirtualServiceStatus(ctx, pinned)
		require.NoError(t, err)
		require.Equal(t, pinned.Incarnation, response.Page.Vs.Incarnation)
		require.True(t, pb.Equal(service.Parent, response.Page.Parent))
		require.Empty(t, response.Page.AcceptedToken)
		require.True(t, response.Page.End.Complete)
		require.Equal(t, phase, response.Page.VsState.Cleanup.Phase)
	}
	checkCleanup(pb.CleanupPhaseReaderSafety)
	recreated, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
		Vs: service, Permit: prepare(pb.KindVirtualService), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	require.NotEqual(t, pinned.Incarnation, recreated.Accepted.Incarnation)
	checkCleanup(pb.CleanupPhaseReaderSafety)
	reader.Release()
	checkCleanup(pb.CleanupPhaseReclamation)
	retiredrecreated, err := publisher.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: name, ExpectedToken: recreated.Accepted.Token})
	require.NoError(t, err)
	_, err = publisher.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequestT{Name: name, ExpectedToken: retiredrecreated.Accepted.Token})
	require.NoError(t, err)
	_, err = publisher.GetVirtualServiceStatus(ctx, pinned)
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = publisher.DeleteService(ctx, &pb.DeleteServiceRequestT{
		Name: name, ExpectedToken: parent.Accepted.Token,
	})
	require.NoError(t, err)
	require.Nil(t, owner.Agent.Prev.Get())
	require.Equal(t, baseline, owner.FreeSize(), "retained bytes: %d", baseline-owner.FreeSize())
	inventoryStore.Bodies.Range(func(key, value any) bool {
		t.Error("object export retained after reclamation")
		return false
	})
}

// Test_ModulePublisher_AcceptedVirtualService verifies that updates and a
// new attachment retain the same registered session table and module link.
func Test_ModulePublisher_AcceptedVirtualService(t *testing.T) {
	dataplane := nativeDataplane(t)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	refuse := false
	attach := func() (*l3b.ModulePublisher, *l3b.PublisherExports) {
		owner, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
		require.NoError(t, err)
		return l3b.NewStandalonePublisher(owner, delivery, cpconfig.WithGenerationCheck(func(old, next *layout.CpConfigGen) error {
			if refuse {
				return status.Error(codes.Unavailable, "publication refused")
			}
			return nil
		}))
	}
	ctx := t.Context()
	publisher, inventoryStore := attach()
	name := strings.Repeat("q", 255)
	prepare := func(kind pb.Kind) []byte {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	grant := prepare(pb.KindVirtualService)
	_, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: grant})
	require.Equal(t, codes.Aborted, status.Code(err))
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: prepare(pb.KindService)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Name = name
	service.MaxSessionSlots = new(uint32(1024))
	service.Parent = &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation}
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{Vs: service, Permit: grant, InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	read := func() *pb.SnapshotPageT {
		response, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: name})
		require.NoError(t, err)
		return response.Page
	}
	initial := read()
	require.True(t, pb.Equal(created.Accepted, initial.Accepted))
	descriptor, slots, states, err := pb.DecodeVirtualState(initial.Chunk)
	require.NoError(t, err)
	require.Nil(t, service.SourceBaseIpv6)
	materialized := pb.Clone(service, pb.GetRootAsVirtualService)
	materialized.SourceBaseIpv6 = make([]byte, 16)
	require.True(t, pb.Equal(materialized, descriptor))
	require.Equal(t, uint32(64), slots)
	require.Len(t, states, 2)
	require.False(t, *states[0].AdminEnabled)
	require.Nil(t, states[0].Real.Key.Port)
	require.NotNil(t, states[1].Real.Key.Port)
	beforeReplay, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	defaults := pb.Clone(service, pb.GetRootAsVirtualService)
	defaults.Ops = new(false)
	defaults.WlcPower = new(uint32(0))
	defaults.SourceBaseIpv6 = make([]byte, 16)
	defaults.Encapsulation = new(pb.EncapsulationIpip)
	defaults.SessionTimeouts = &pb.SessionTimeoutsT{Udp: new(uint32(60_000)), Other: new(uint32(60_000))}
	repeated, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequestT{Vs: defaults, ExpectedToken: created.Accepted.Token})
	require.NoError(t, err)
	require.True(t, pb.Equal(created.Accepted, repeated.Accepted))
	require.True(t, pb.Equal(initial, read()))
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
			body, ok := inventoryStore.Bodies.Load(&working.CpObject.Entity)
			require.True(t, ok)
			current, _, currentStates, err := pb.DecodeVirtualState(body.([]byte))
			require.NoError(t, err)
			for idx, member := range current.Reals.Members {
				require.Equal(t, member.Key.Port != nil, reals[idx].PortPresent == 1)
				require.EqualValues(t, pb.Value(member.Key.Port), reals[idx].Port)
				for _, state := range currentStates {
					if pb.Equal(state.Real.Key, member.Key) {
						require.Equal(t, state.Real.Incarnation, reals[idx].Incarnation[:])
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
	members, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{Parent: service.Parent})
	require.NoError(t, err)
	require.Len(t, members.Page.Members, 1)
	require.Equal(t, created.Accepted.Incarnation, members.Page.Members[0].Ref.Incarnation)
	moduleName := strings.Repeat("q", 78) + "Q"
	moduleGrant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: moduleName})
	require.NoError(t, err)
	target := &pb.ObjectRefT{Name: name, Incarnation: []byte("stale")}
	config := &pb.ModuleConfigT{Name: moduleName, Services: &pb.ServiceListT{Members: []*pb.ServiceBindingT{{Service: target, MembershipRevision: members.Page.MembershipRevision}}}, Metadata: "first"}
	createModule := &pb.CreateModuleConfigRequestT{Config: config, Permit: moduleGrant.Permit}
	_, err = publisher.CreateModuleConfig(ctx, createModule)
	require.Equal(t, codes.Aborted, status.Code(err))
	target.Incarnation = parent.Accepted.Incarnation
	module, err := publisher.CreateModuleConfig(ctx, createModule)
	require.NoError(t, err)
	state := &pb.UpdateRealServerStateRequestT{Name: name, ExpectedToken: initial.Accepted.Token, Targets: []*pb.SetStateT{{Real: states[1].Real, Enabled: new(true)}}}
	refuse = true
	_, err = publisher.UpdateRealServerState(ctx, state)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.True(t, pb.Equal(initial, read()))
	refuse = false
	enabled, err := publisher.UpdateRealServerState(ctx, state)
	require.NoError(t, err)
	require.NotEqual(t, state.ExpectedToken, enabled.Accepted.Token)
	_, err = publisher.UpdateRealServerState(ctx, state)
	require.Equal(t, codes.Aborted, status.Code(err))
	state.ExpectedToken = enabled.Accepted.Token
	before, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	replay, err := publisher.UpdateRealServerState(ctx, state)
	require.NoError(t, err)
	require.True(t, pb.Equal(enabled.Accepted, replay.Accepted))
	after, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, created.Accepted.Incarnation, enabled.Accepted.Incarnation)
	current := read()
	require.True(t, pb.Equal(enabled.Accepted, current.Accepted))
	descriptor, _, states, err = pb.DecodeVirtualState(current.Chunk)
	require.NoError(t, err)
	require.True(t, pb.Equal(materialized, descriptor))
	require.False(t, *states[0].AdminEnabled)
	require.True(t, *states[1].AdminEnabled)
	require.Equal(t, uint32(1), states[0].ConfiguredWeight)
	require.Equal(t, uint32(1), states[1].ConfiguredWeight)
	require.Same(t, original, lookupTable())
	getModule := func() *pb.SnapshotPageT {
		result, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequestT{Name: moduleName})
		require.NoError(t, err)
		return result.Page
	}
	confirmed := pb.Clone(config, pb.GetRootAsModuleConfig)
	confirmed.Confirmed = &pb.BindingListT{Members: members.Page.References()}
	expected, err := pb.EncodeModuleConfigExport(confirmed)
	require.NoError(t, err)
	require.Equal(t, expected, getModule().Chunk)
	t.Run("invalid confirmed links", func(t *testing.T) {
		generation, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer generation.Release()
		entity := &generation.LookupModule("l3b", moduleName).Entity
		exports := &inventoryStore.Bodies
		original, ok := exports.Load(entity)
		require.True(t, ok)
		defer exports.Store(entity, original)
		for _, fault := range []string{"missing parent", "excluded link"} {
			invalid := pb.Clone(confirmed, pb.GetRootAsModuleConfig)
			if fault == "missing parent" {
				invalid.Services = &pb.ServiceListT{}
			} else {
				invalid.ExcludedVips = []*pb.VipT{{Address: service.Key.Vip}}
			}
			require.NoError(t, invalid.Validate())
			encoded, err := pb.EncodeModuleConfigExport(invalid)
			require.NoError(t, err)
			exports.Store(entity, encoded)
			_, err = publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequestT{Name: moduleName})
			require.Equal(t, codes.Unavailable, status.Code(err), fault)
		}
	})
	update := &pb.UpdateModuleConfigRequestT{Config: config, ExpectedToken: module.Accepted.Token}
	acceptedModule := getModule().Accepted
	for _, invalid := range []string{moduleName + "x", name} {
		bad := pb.Clone(config, pb.GetRootAsModuleConfig)
		bad.Name = invalid
		_, err := publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{Config: bad, ExpectedToken: acceptedModule.Token})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.True(t, pb.Equal(acceptedModule, getModule().Accepted))
	}
	t.Run("accepted snapshots during worker adoption", func(t *testing.T) {
		worker := dataplane.Instance().Dp.Workers.Get().Get()
		installed := worker.ConfigGenEctx.Load()
		worker.ConfigGenEctx.Store(nil)
		defer worker.ConfigGenEctx.Store(installed)
		observed, err := publisher.GetServiceStatus(ctx, &pb.GetServiceStatusRequestT{Name: name})
		require.NoError(t, err)
		require.Equal(t, pb.AdoptionPending, observed.Page.Adoption)
		stored, err := publisher.GetService(ctx, &pb.GetServiceRequestT{Name: name})
		require.NoError(t, err)
		require.Equal(t, observed.Page.AcceptedToken, stored.Page.Accepted.Token)
		virtual, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: name})
		require.NoError(t, err)
		require.True(t, pb.Equal(current, virtual.Page))
		bindings, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequestT{Name: config.Name})
		require.NoError(t, err)
		require.True(t, pb.Equal(acceptedModule, bindings.Page.Accepted))
		require.Equal(t, expected, bindings.Page.Chunk)
		_, err = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{Config: config, ExpectedToken: acceptedModule.Token})
		require.Equal(t, codes.Unavailable, status.Code(err))
	})
	config.Services.Members[0].MembershipRevision = []byte("stale")
	_, err = publisher.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	config.Services = checkedService(t, publisher, target, members.Page.References()...)
	refreshed, err := publisher.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	update.ExpectedToken = refreshed.Accepted.Token
	equal, err := publisher.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	require.True(t, pb.Equal(refreshed.Accepted, equal.Accepted))
	config.Metadata = "second"
	changed, err := publisher.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	require.NotEqual(t, update.ExpectedToken, changed.Accepted.Token)
	_, err = publisher.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	update.ExpectedToken = changed.Accepted.Token
	_, err = publisher.UpdateService(ctx, &pb.UpdateServiceRequestT{
		Name: name, ExpectedToken: parent.Accepted.Token, PolicyRef: &pb.PolicyRefT{Source: "test", Key: "updated"},
	})
	require.NoError(t, err)
	removeParent := &pb.DeleteServiceRequestT{Name: name, ExpectedToken: parent.Accepted.Token}
	_, err = publisher.DeleteService(ctx, removeParent)
	require.Equal(t, codes.Aborted, status.Code(err))
	group, err := publisher.GetService(ctx, &pb.GetServiceRequestT{Name: name})
	require.NoError(t, err)
	removeParent.ExpectedToken = group.Page.Accepted.Token
	_, err = publisher.DeleteService(ctx, removeParent)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	remove := &pb.DeleteVirtualServiceRequestT{Name: name, ExpectedToken: created.Accepted.Token}
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.Aborted, status.Code(err))
	remove.ExpectedToken = enabled.Accepted.Token
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	config.Services = &pb.ServiceListT{}
	unlinked, err := publisher.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	confirmed = pb.Clone(config, pb.GetRootAsModuleConfig)
	confirmed.Confirmed = &pb.BindingListT{}
	expected, err = pb.EncodeModuleConfigExport(confirmed)
	require.NoError(t, err)
	require.Equal(t, expected, getModule().Chunk)
	require.Same(t, original, lookupTable())
	_, err = publisher.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequestT{Name: moduleName, ExpectedToken: unlinked.Accepted.Token})
	require.NoError(t, err)
	retired, err := publisher.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: name, ExpectedToken: remove.ExpectedToken})
	require.NoError(t, err)
	remove.ExpectedToken = retired.Accepted.Token
	current = read()
	refuse = true
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Same(t, original, lookupTable())
	require.True(t, pb.Equal(current, read()))
	refuse = false
	held, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer held.Release()
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.NoError(t, err)
	latest, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer latest.Release()
	require.Len(t, latest.Objects(), 3)
	require.Len(t, held.Objects(), 5)
	shared := held.LookupObject("l3b_ownership", "reverse")
	require.NotNil(t, shared)
	require.Same(t, shared, latest.LookupObject("l3b_ownership", "reverse"))
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.NotFound, status.Code(err))
	service.MaxSessionSlots = new(uint32(1024))
	reborn, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{Vs: service, Permit: prepare(pb.KindVirtualService), InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	require.NotEqual(t, created.Accepted.Incarnation, reborn.Accepted.Incarnation)
	require.NotSame(t, original, lookupTable())
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.Aborted, status.Code(err))
	retired, err = publisher.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: name, ExpectedToken: checkRealContinuity(t, publisher, read())})
	require.NoError(t, err)
	remove.ExpectedToken = retired.Accepted.Token
	_, err = publisher.DeleteVirtualService(ctx, remove)
	require.NoError(t, err)
	_, err = publisher.DeleteService(ctx, removeParent)
	require.NoError(t, err)
}

// checkRealContinuity uses two keys that differ only by port presence.
func checkRealContinuity(t *testing.T, publisher *l3b.ModulePublisher, initial *pb.SnapshotPageT) []byte {
	t.Helper()
	ctx := t.Context()
	service, _, states, err := pb.DecodeVirtualState(initial.Chunk)
	require.NoError(t, err)
	require.Len(t, states, 2)
	portZero := states[1].Real
	require.NotNil(t, portZero.Key.Port)
	require.Zero(t, pb.Value(portZero.Key.Port))
	change := &pb.UpdateRealServerStateRequestT{
		Name: service.Name, ExpectedToken: initial.Accepted.Token,
		Targets: []*pb.SetStateT{{Real: portZero, Enabled: new(true)}},
	}
	enabled, err := publisher.UpdateRealServerState(ctx, change)
	require.NoError(t, err)
	update := &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: enabled.Accepted.Token}
	replace := func() []pb.AcceptedRealT {
		result, err := publisher.UpdateVirtualService(ctx, update)
		require.NoError(t, err)
		require.NotEqual(t, update.ExpectedToken, result.Accepted.Token)
		update.ExpectedToken = result.Accepted.Token
		response, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: service.Name})
		require.NoError(t, err)
		stored, _, records, err := pb.DecodeVirtualState(response.Page.Chunk)
		require.NoError(t, err)
		require.True(t, pb.Equal(service, stored))
		require.Len(t, records, len(service.Reals.Members))
		return records
	}
	withPort, withoutPort := service.Reals.Members[0], service.Reals.Members[1]
	service.Reals = &pb.RealListT{Members: []*pb.RealT{withoutPort, withPort}}
	reordered := replace()
	require.True(t, pb.Equal(states[0].Real, reordered[0].Real))
	require.False(t, *reordered[0].AdminEnabled)
	require.True(t, pb.Equal(portZero, reordered[1].Real))
	require.True(t, *reordered[1].AdminEnabled)
	require.Equal(t, uint32(1), reordered[1].ConfiguredWeight)
	service.Reals = &pb.RealListT{Members: []*pb.RealT{withoutPort}}
	require.True(t, pb.Equal(states[0].Real, replace()[0].Real))
	service.Reals = &pb.RealListT{Members: []*pb.RealT{withPort, withoutPort}}
	returned := replace()
	require.True(t, pb.Equal(states[0].Real, returned[0].Real))
	require.NotEqual(t, portZero.Incarnation, returned[1].Real.Incarnation)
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
	other := l3b.NewModulePublisher(owner, delivery)
	ctx := t.Context()
	create := func(name string) {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: name})
		require.NoError(t, err)
		_, err = publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: grant.Permit})
		require.NoError(t, err)
	}
	create("service")
	create("Service")
	first, err := publisher.ListServices(ctx, &pb.ListServicesRequestT{Limit: 1})
	require.NoError(t, err)
	require.Len(t, first.Page.Members, 1)
	require.Equal(t, "Service", first.Page.Members[0].Ref.Name)
	cursor := first.Page.NextCursor
	require.NotEmpty(t, cursor)
	_, err = other.ListServices(ctx, &pb.ListServicesRequestT{Cursor: cursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	_, err = publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequestT{Cursor: cursor})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	for idx := range cursor {
		damaged := append([]byte(nil), cursor...)
		damaged[idx] ^= 1
		_, err = publisher.ListServices(ctx, &pb.ListServicesRequestT{Cursor: damaged})
		require.Equal(t, codes.InvalidArgument, status.Code(err), "byte %d", idx)
	}
	altered := append([]byte(nil), cursor[:len(cursor)-crc32.Size]...)
	altered[len(altered)-1] ^= 1
	altered = binary.BigEndian.AppendUint32(altered, crc32.ChecksumIEEE(altered))
	_, err = publisher.ListServices(ctx, &pb.ListServicesRequestT{Cursor: altered})
	require.Equal(t, codes.Aborted, status.Code(err))
	second, err := publisher.ListServices(ctx, &pb.ListServicesRequestT{Cursor: cursor})
	require.NoError(t, err)
	require.True(t, second.Page.Complete)
	require.Len(t, second.Page.Members, 1)
	require.Equal(t, "service", second.Page.Members[0].Ref.Name)
	create("another")
	_, err = publisher.ListServices(ctx, &pb.ListServicesRequestT{Cursor: cursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	temporary, err := publisher.GetService(ctx, &pb.GetServiceRequestT{Name: "another"})
	require.NoError(t, err)
	_, err = publisher.DeleteService(ctx, &pb.DeleteServiceRequestT{Name: "another", ExpectedToken: temporary.Page.Accepted.Token})
	require.NoError(t, err)
	_, err = publisher.ListServices(ctx, &pb.ListServicesRequestT{Cursor: cursor})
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
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent := func(name string) *pb.ObjectRefT {
		t.Helper()
		created, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: permit(pb.KindService, name)})
		require.NoError(t, err)
		return &pb.ObjectRefT{Name: name, Incarnation: created.Accepted.Incarnation}
	}
	left, right := parent("Group"), parent("group")
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	request := func(group *pb.ObjectRefT, name string, address byte) *pb.CreateVirtualServiceRequestT {
		t.Helper()
		service, _, _, err := pb.DecodeVirtualState(fixture.Export)
		require.NoError(t, err)
		service.Name, service.Parent = name, group
		service.Key.Vip = []byte{192, 0, 2, address}
		service.MaxSessionSlots = new(uint32(1024))
		return &pb.CreateVirtualServiceRequestT{
			Vs:                  service,
			Permit:              permit(pb.KindVirtualService, name),
			InitialSessionSlots: new(uint32(64)),
		}
	}
	members := map[string]*pb.ObjectRefT{}
	create := func(candidate *pb.CreateVirtualServiceRequestT) []byte {
		t.Helper()
		created, err := publisher.CreateVirtualService(ctx, candidate)
		require.NoError(t, err)
		name := candidate.Vs.Name
		members[name] = &pb.ObjectRefT{Name: name, Incarnation: created.Accepted.Incarnation}
		return created.Accepted.Token
	}
	create(request(right, "b", 2))
	create(request(left, "a", 1))
	create(request(right, "B", 4))
	first := request(left, "A", 3)
	token := create(first)
	page := func(group *pb.ObjectRefT, cursor []byte, limit uint32, names ...string) []byte {
		t.Helper()
		response, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{Parent: group, Cursor: cursor, Limit: limit})
		require.NoError(t, err)
		got := response.Page
		require.NotNil(t, got)
		require.Len(t, got.Members, len(names))
		for idx, name := range names {
			require.True(t, pb.Equal(members[name], got.Members[idx].Ref), "want %s, got %v", name, got.Members[idx])
		}
		require.Equal(t, limit == 0, got.Complete)
		require.Equal(t, got.Complete, len(got.NextCursor) == 0)
		return got.NextCursor
	}
	reject := func(group *pb.ObjectRefT, cursor []byte, code codes.Code) {
		t.Helper()
		response, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{Parent: group, Cursor: cursor})
		require.Equal(t, code, status.Code(err))
		require.Nil(t, response)
	}
	all := page(nil, nil, 1, "A")
	leftCursor := page(left, nil, 1, "A")
	rightCursor := page(right, nil, 1, "B")
	reject(right, leftCursor, codes.Aborted)
	reject(nil, leftCursor, codes.Aborted)
	reject(left, all, codes.Aborted)
	reject(&pb.ObjectRefT{Name: left.Name}, nil, codes.InvalidArgument)
	reject(&pb.ObjectRefT{Name: "missing", Incarnation: left.Incarnation}, nil, codes.NotFound)
	reject(&pb.ObjectRefT{Name: left.Name, Incarnation: right.Incarnation}, nil, codes.Aborted)
	reject(left, make([]byte, 1025), codes.InvalidArgument)
	response, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{Parent: left, Limit: 1001})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, response)

	first.Vs.Metadata = "updated"
	updated, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequestT{Vs: first.Vs, ExpectedToken: token})
	require.NoError(t, err)
	require.NotEqual(t, token, updated.Accepted.Token)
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
	response, err = publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{Parent: left, Cursor: leftCursor})
	close(release)
	require.Equal(t, codes.Unavailable, status.Code(<-finished))
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, response)
	page(left, leftCursor, 0, "a")
	page(nil, all, 0, "B", "a", "b")
	check = nil
	remove := &pb.DeleteVirtualServiceRequestT{Name: "C", ExpectedToken: create(candidate)}
	reject(nil, all, codes.Aborted)
	reject(left, leftCursor, codes.Aborted)
	page(right, rightCursor, 0, "b")
	retired, err := publisher.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: remove.Name, ExpectedToken: remove.ExpectedToken})
	require.NoError(t, err)
	remove.ExpectedToken = retired.Accepted.Token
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
	for _, stale := range [][]byte{leftCursor, withChild} {
		reject(left, stale, codes.Aborted)
	}
	for _, stale := range [][]byte{all, withAll} {
		reject(nil, stale, codes.Aborted)
	}
	page(right, rightCursor, 0, "b")

	leftCursor = page(left, nil, 1, "A")
	successor, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	reject(nil, nil, codes.Unavailable)
	reject(left, leftCursor, codes.Unavailable)
	require.Error(t, l3b.NewModulePublisher(successor, delivery).AvailabilityError())
	successorPublisher := l3b.NewModulePublisher(successor, delivery)
	_, err = successorPublisher.ListServices(ctx, &pb.ListServicesRequestT{})
	require.Equal(t, codes.Unavailable, status.Code(err))
}

// Test_ModulePublisher_RetainedInventoryGate verifies that an incomplete
// retained identity blocks reads and grants before any lookup can report absence.
func Test_ModulePublisher_RetainedInventoryGate(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: "parent"})
	require.NoError(t, err)
	_, err = publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: grant.Permit})
	require.NoError(t, err)
	successor, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	entries := generation.Objects()
	parents := entries[:0]
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name, "group-") {
			parents = append(parents, entry)
		}
	}
	entries = parents
	require.Len(t, entries, 1)
	entry := entries[0]
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
	saved := record.Incarnation
	defer func() { record.Incarnation = saved }()
	record.Incarnation = [32]byte{}
	publisher = l3b.NewModulePublisher(successor, delivery)
	missing := &pb.ObjectRefT{Name: "missing", Incarnation: saved[:]}
	for _, tc := range []struct {
		name    string
		request *pb.ListVirtualServicesRequestT
	}{
		{"all", &pb.ListVirtualServicesRequestT{}},
		{"missing parent", &pb.ListVirtualServicesRequestT{Parent: missing}},
		{"invalid limit", &pb.ListVirtualServicesRequestT{Limit: 1001}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := publisher.ListVirtualServices(ctx, tc.request)
			require.Nil(t, response)
			require.Equal(t, codes.Unavailable, status.Code(err))
		})
	}
	t.Run("read", func(t *testing.T) {
		response, err := publisher.GetService(ctx, &pb.GetServiceRequestT{Name: missing.Name})
		require.Nil(t, response)
		require.Equal(t, codes.Unavailable, status.Code(err))
	})
	t.Run("grant", func(t *testing.T) {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: missing.Name})
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Nil(t, grant)
	})
}

func Test_ModulePublisher_ConfirmedMembership(t *testing.T) {
	dp := nativeDataplane(t)
	ctx := t.Context()
	delivery := cpconfig.WithDelivery(dp.Deliver)
	require.NoError(t, cpconfig.UpdateModules(dp.Instance(), nil, delivery))
	attach := func() *l3b.ModulePublisher {
		owner, err := agent.Attach(dp.Instance(), "l3b", 32<<20)
		require.NoError(t, err)
		return l3b.NewModulePublisher(owner, delivery)
	}
	p := attach()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		r, err := p.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return r.Permit
	}
	parent, err := p.CreateService(ctx, &pb.CreateServiceRequestT{Name: "web", PolicyRef: &pb.PolicyRefT{Source: "test", Key: "web"}, Permit: permit(pb.KindService, "web")})
	require.NoError(t, err)
	ref := &pb.ObjectRefT{Name: "web", Incarnation: parent.Accepted.Incarnation}
	list := func() *pb.InventoryPageT {
		t.Helper()
		r, err := p.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{Parent: ref, Limit: 1})
		require.NoError(t, err)
		require.NotEmpty(t, r.Page.MembershipRevision)
		return r.Page
	}
	global := func() *pb.InventoryPageT {
		t.Helper()
		r, err := p.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{})
		require.NoError(t, err)
		require.NotEmpty(t, r.Page.MembershipRevision)
		return r.Page
	}
	initial := global()
	require.Empty(t, initial.Members)
	require.True(t, pb.Equal(initial, global()))
	empty := list()
	require.Empty(t, empty.Members)
	create := func(name string, port uint32) *pb.ObjectRefT {
		t.Helper()
		base, _, _ := realUpdateFixture(t, pb.SchedulerHash)
		vs, _, _, err := pb.DecodeVirtualState(base.Export)
		require.NoError(t, err)
		vs.Name, vs.Parent, vs.Key.Port = name, ref, &port
		vs.MaxSessionSlots = new(uint32(64))
		r, err := p.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{Vs: vs, Permit: permit(pb.KindVirtualService, name), InitialSessionSlots: new(uint32(64))})
		require.NoError(t, err)
		return &pb.ObjectRefT{Name: name, Incarnation: r.Accepted.Incarnation}
	}
	get := func(name string) *pb.SnapshotPageT {
		t.Helper()
		r, err := p.GetModuleConfig(ctx, &pb.GetModuleConfigRequestT{Name: name})
		require.NoError(t, err)
		return r.Page
	}
	update := func(name string, links *pb.ServiceListT) error {
		t.Helper()
		_, err := p.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{Config: &pb.ModuleConfigT{Name: name, Services: links}, ExpectedToken: get(name).Accepted.Token})
		return err
	}
	http := create("http", 80)
	first := checkedService(t, p, ref, http)
	require.NotEqual(t, empty.MembershipRevision, first.Members[0].MembershipRevision)
	for _, name := range []string{"left", "right"} {
		_, err = p.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequestT{Config: &pb.ModuleConfigT{Name: name, Services: first}, Permit: permit(pb.KindModuleConfig, name)})
		require.NoError(t, err)
	}
	base, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	baseVS, _, _, err := pb.DecodeVirtualState(base.Export)
	require.NoError(t, err)
	baseVIP := baseVS.Key.Vip
	_, err = p.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequestT{Config: &pb.ModuleConfigT{Name: "isolated", Services: first, ExcludedVips: []*pb.VipT{{Address: baseVIP}}}, Permit: permit(pb.KindModuleConfig, "isolated")})
	require.NoError(t, err)
	before := get("left")
	https := create("https", 443)
	require.Equal(t, before.Chunk, get("left").Chunk)
	require.Equal(t, codes.Aborted, status.Code(update("left", first)))
	both := checkedService(t, p, ref, http, https)
	isolated := get("isolated")
	require.Equal(t, codes.FailedPrecondition, status.Code(update("isolated", both)))
	require.True(t, pb.Equal(isolated, get("isolated")))
	require.NoError(t, update("left", both))
	require.NoError(t, update("right", both))
	for _, name := range []string{"left", "right"} {
		status, err := p.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequestT{Name: name})
		require.NoError(t, err)
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		_, err = p.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{
			Config: &pb.ModuleConfigT{Name: name, Services: both}, ExpectedToken: get(name).Accepted.Token,
			ExpectedPublication: status.Page.TargetPublication, AdmitBeforeMs: new(now + 10000),
		})
		require.NoError(t, err)
	}
	page := list()
	require.NotEmpty(t, page.NextCursor)
	current, err := p.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: "http"})
	require.NoError(t, err)
	retired, err := p.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: "http", ExpectedToken: current.Page.Accepted.Token})
	require.NoError(t, err)
	descriptor, _, _, err := pb.DecodeVirtualState(current.Page.Chunk)
	require.NoError(t, err)
	_, err = p.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequestT{Vs: descriptor, ExpectedToken: current.Page.Accepted.Token})
	require.Equal(t, codes.Aborted, status.Code(err))
	_, err = p.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{Parent: ref, Cursor: page.NextCursor, Limit: 1})
	require.Equal(t, codes.Aborted, status.Code(err))
	rows := global().Members
	require.Len(t, rows, 2)
	require.Equal(t, "http", rows[0].Ref.Name)
	require.True(t, rows[0].Retiring)
	require.Equal(t, retired.Accepted.Token, rows[0].Token)
	require.True(t, pb.Equal(ref, rows[0].Parent))
	require.True(t, pb.Equal(descriptor.Key, rows[0].Key))
	require.False(t, rows[1].Retiring)
	remaining := checkedService(t, p, ref, https)
	_, err = p.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{Config: &pb.ModuleConfigT{Name: "isolated", Services: remaining, ExcludedVips: []*pb.VipT{{Address: baseVIP}}}, ExpectedToken: isolated.Accepted.Token})
	require.NoError(t, err)
	require.NoError(t, update("left", remaining))
	remove := &pb.DeleteVirtualServiceRequestT{Name: "http", ExpectedToken: retired.Accepted.Token}
	_, err = p.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.NoError(t, update("right", remaining))
	confirmed := get("right")
	_, err = p.DeleteVirtualService(ctx, remove)
	require.NoError(t, err)
	require.Equal(t, confirmed.Chunk, get("right").Chunk)
	require.True(t, pb.Equal(https, list().Members[0].Ref))
	compact := func() *pb.SnapshotPageT {
		t.Helper()
		before := get("isolated")
		cfg := &pb.ModuleConfigT{Name: "isolated", Metadata: "", Services: remaining, ExcludedVips: []*pb.VipT{{Address: baseVIP}}}
		_, err := p.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{
			Config: cfg, ExpectedToken: before.Accepted.Token, CompactExcludedVips: []*pb.VipT{{Address: baseVIP}},
		})
		require.NoError(t, err)
		return get("isolated")
	}
	blocked := get("isolated")
	require.True(t, pb.Equal(blocked, compact()))
	active, err := p.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: "https"})
	require.NoError(t, err)
	beforeRetire := global()
	require.NotEqual(t, initial.MembershipRevision, beforeRetire.MembershipRevision)
	last, err := p.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: "https", ExpectedToken: active.Page.Accepted.Token})
	require.NoError(t, err)
	require.True(t, pb.Equal(blocked, compact()))
	for _, name := range []string{"left", "right"} {
		require.NoError(t, update(name, &pb.ServiceListT{}))
	}
	require.True(t, pb.Equal(blocked, compact()))
	retiringGlobal := global()
	require.NotEqual(t, beforeRetire.MembershipRevision, retiringGlobal.MembershipRevision)
	_, err = p.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequestT{Name: "https", ExpectedToken: last.Accepted.Token})
	require.NoError(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(update("isolated", &pb.ServiceListT{})))
	final := global()
	require.Empty(t, final.Members)
	require.NotEqual(t, initial.MembershipRevision, final.MembershipRevision)
	require.NotEqual(t, retiringGlobal.MembershipRevision, final.MembershipRevision)
	require.True(t, pb.Equal(final, global()))
	pruned := compact()
	cfg := &pb.ModuleConfigT{Name: "isolated", Metadata: "", Services: remaining, Confirmed: &pb.BindingListT{}}
	body, err := pb.EncodeModuleConfigExport(cfg)
	require.NoError(t, err)
	require.Equal(t, body, pruned.Chunk)
	fresh := create("https", 443)
	links := checkedService(t, p, ref, fresh)
	require.Equal(t, codes.FailedPrecondition, status.Code(update("isolated", links)))
	publication, err := p.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequestT{Name: "isolated"})
	require.NoError(t, err)
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	_, err = p.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{
		Config: &pb.ModuleConfigT{Name: "isolated", Services: links}, ExpectedToken: get("isolated").Accepted.Token,
		ExpectedPublication: publication.Page.TargetPublication, AdmitBeforeMs: new(now + 10000),
	})
	require.NoError(t, err)
	cfg.Services = links
	cfg.Confirmed.Members = []*pb.ObjectRefT{fresh}
	body, err = pb.EncodeModuleConfigExport(cfg)
	require.NoError(t, err)
	require.Equal(t, body, get("isolated").Chunk)
}
