//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3BModule_VIPCounterPeriod checks carried and released Echo slots.
func Test_L3BModule_VIPCounterPeriod(t *testing.T) {
	dataplane, client := sessionGateway(t)
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	_, err = client.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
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
	config := &pb.ModuleConfig{Name: "test", Services: checkedService(t, client, service.Parent, ref)}
	module, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: config,
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, config.Name),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	token := module.Accepted.Token
	update := func(metadata string, members ...*pb.ObjectRef) {
		t.Helper()
		restore := len(config.Services.GetMembers()) == 0 && len(members) != 0
		config.Metadata, config.Services = new(metadata), checkedService(t, client, service.Parent, members...)
		request := &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: token}
		if restore {
			_, err := client.UpdateModuleConfig(ctx, request)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			current, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: config.Name})
			require.NoError(t, err)
			now, err := objectshm.MonotonicMillis()
			require.NoError(t, err)
			request.ExpectedPublication = current.Page.TargetPublication
			request.AdmitBeforeMs = new(now + 10000)
		}
		response, err := client.UpdateModuleConfig(ctx, request)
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
		require.Len(t, page.Groups, 2+len(config.Services.GetMembers()))
		if len(config.Services.GetMembers()) == 0 {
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
	update("briefly absent")
	read(0)
	update("back in retained slot", ref)
	read(1)
}
