//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3BModule_VIPCounterPeriod checks carried and released Echo slots.
func Test_L3BModule_VIPCounterPeriod(t *testing.T) {
	dataplane, client := sessionGateway(t)
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.KindService, "parent")})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(1024))
	created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{
		Vs:                  service,
		Permit:              permit(pb.KindVirtualService, service.Name),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRefT{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	config := &pb.ModuleConfigT{Name: "test", Services: checkedService(t, client, service.Parent, ref)}
	module, err := pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{
		Config: config,
		Permit: permit(pb.KindModuleConfig, config.Name),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	token := module.Accepted.Token
	update := func(metadata string, members ...*pb.ObjectRefT) {
		t.Helper()
		restore := len(config.Services.Members) == 0 && len(members) != 0
		config.Metadata, config.Services = metadata, checkedService(t, client, service.Parent, members...)
		request := &pb.UpdateModuleConfigRequestT{Config: config, ExpectedToken: token}
		if restore {
			_, err := pb.Call(ctx, client.UpdateModuleConfig, request)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			current, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: config.Name})
			require.NoError(t, err)
			now, err := objectshm.MonotonicMillis()
			require.NoError(t, err)
			request.ExpectedPublication = current.Page.TargetPublication
			request.AdmitBeforeMs = new(now + 10000)
		}
		response, err := pb.Call(ctx, client.UpdateModuleConfig, request)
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
		response, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: config.Name})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, token, page.AcceptedToken)
		require.Equal(t, module.Accepted.Incarnation, page.Object.Incarnation)
		require.Len(t, page.Groups, 2+len(config.Services.Members))
		if len(config.Services.Members) == 0 {
			return nil
		}
		echo := page.Groups[2]
		require.Equal(t, append([]byte("echo:"), 4, 192, 0, 2, 20), echo.SemanticId)
		require.Equal(t, page.TargetPublication, echo.Provenance)
		require.Equal(t, pb.AvailabilityAvailable, echo.Availability)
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
	update("briefly absent")
	read(0)
	update("back in retained slot", ref)
	read(1)
}
