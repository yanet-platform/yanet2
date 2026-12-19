//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_VIPCounterPeriod verifies that an Echo counter starting over
// in a reused slot cannot report its former accumulation identity.
func Test_L3BModule_VIPCounterPeriod(t *testing.T) {
	dataplane, client := sessionGateway(t)
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(1024))
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  service,
		Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	config := &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{Members: []*pb.ObjectRef{ref}}}
	module, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: config,
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, config.Name),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	token := module.Accepted.Token
	update := func(metadata string, members ...*pb.ObjectRef) {
		t.Helper()
		config.Metadata, config.Bindings.Members = &metadata, members
		response, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: token})
		require.NoError(t, err)
		require.Equal(t, module.Accepted.Incarnation, response.Accepted.Incarnation)
		require.NotEqual(t, token, response.Accepted.Token)
		token = response.Accepted.Token
	}
	frame := nativeFrame(t, false, layers.IPProtocolICMPv4, "10.0.0.1", "192.0.2.20", 0, 0)
	send := func() {
		t.Helper()
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		require.Zero(t, result.Output[0][34])
	}
	read := func(packets uint64) []byte {
		t.Helper()
		response, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: config.Name})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, token, page.AcceptedToken)
		require.Equal(t, module.Accepted.Incarnation, page.Object.Incarnation)
		require.Len(t, page.Groups, 2+len(config.Bindings.Members))
		if len(config.Bindings.Members) == 0 {
			return nil
		}
		echo := page.Groups[2]
		require.Equal(t, append([]byte("echo:"), 4, 192, 0, 2, 20), echo.SemanticId)
		require.Equal(t, page.TargetPublication, echo.Provenance)
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, echo.Availability)
		require.NotEmpty(t, echo.AccumulationId)
		require.Len(t, echo.Values, 1)
		require.Equal(t, "replied", echo.Values[0].Metric)
		require.Equal(t, &packets, echo.Values[0].Packets)
		require.Equal(t, new(packets*uint64(len(frame))), echo.Values[0].Bytes)
		return echo.AccumulationId
	}
	send()
	before := read(1)
	update("retained", ref)
	require.Equal(t, before, read(1))
	// An absent counter survives one replacement. A second releases its slot.
	update("removed")
	read(0)
	update("still absent")
	read(0)
	update("restored", ref)
	after := read(0)
	send()
	require.Equal(t, after, read(1))
	require.NotEqual(t, before, after, "the VIP counter restarted from zero")
	update("briefly absent")
	read(0)
	update("back in retained slot", ref)
	short := read(1)
	require.NotEqual(t, after, short)
	require.NotEqual(t, before, short)

	t.Run("future binding", func(t *testing.T) {
		previous, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer previous.Release()
		record := (*layout.ModuleConfig)(unsafe.Pointer(previous.LookupModule("l3b", config.Name)))
		require.EqualValues(t, 1, record.EchoGroupCount)
		future := previous.Gen.Gen + 5
		record.EchoGroups.Get().BindingEpoch = future
		update("repair", ref)
		repaired := read(1)
		require.NotEqual(t, short, repaired)
		require.Equal(t, future, record.EchoGroups.Get().BindingEpoch)
		update("stable", ref)
		require.Equal(t, repaired, read(1))
	})
}
