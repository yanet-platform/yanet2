//go:build linux && (amd64 || arm64)

package l3b_test

import (
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_StatusObservation distinguishes a detached module from an idle participant.
func Test_L3BModule_StatusObservation(t *testing.T) {
	dataplane, client := sessionGateway(t)
	ctx := t.Context()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	_, err = client.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(1024))
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	config := &pb.ModuleConfig{Name: "test", Services: checkedService(t, client, service.Parent, ref)}
	module, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: prepare(pb.Kind_KIND_MODULE_CONFIG, config.Name)})
	require.NoError(t, err)
	read := func() *pb.PublicationStatusPage {
		t.Helper()
		result, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: config.Name})
		require.NoError(t, err)
		page := result.GetPage()
		require.True(t, page.GetEnd().GetComplete())
		require.Equal(t, module.Accepted.Token, page.GetAcceptedToken())
		require.Equal(t, module.Accepted.Incarnation, page.GetObject().GetIncarnation())
		return page
	}
	detached := read()
	nativePipeline(t, dataplane)
	idle := read()
	require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, idle.Adoption)
	require.NotEmpty(t, idle.Workers)
	result, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Incarnation: ref.Incarnation})
	require.NoError(t, err)
	page := result.GetPage()
	require.True(t, page.GetEnd().GetComplete())
	require.True(t, proto.Equal(ref, page.GetVs()))
	require.True(t, proto.Equal(service.Parent, page.GetParent()))
	require.Equal(t, created.Accepted.Token, page.GetAcceptedToken())
	require.Len(t, page.GetReals(), 2)
	t.Logf("detached=%s workers=%d, attached idle=%s workers=%d, VS groups=%d, module groups=%d", detached.Adoption, len(detached.Workers), idle.Adoption, len(idle.Workers), len(page.Groups), len(idle.Groups))
	t.Run("detached", func(t *testing.T) {
		require.Equal(t, pb.Adoption_ADOPTION_NOT_APPLICABLE, detached.Adoption)
		require.Empty(t, detached.Workers)
	})
	require.Len(t, page.Groups, 3)
	require.Len(t, idle.Groups, 3)
	require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, detached.Groups[0].Availability)
	require.Empty(t, detached.Groups[0].Values)
	require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, idle.Groups[0].Availability)
	require.NotEmpty(t, idle.Groups[0].AccumulationId)
	require.Equal(t, idle.TargetPublication, page.VsState.Publication)
	require.NotEqual(t, detached.TargetPublication, idle.TargetPublication)
	for _, group := range page.Groups {
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
		require.Equal(t, page.VsState.Publication, group.Provenance)
		require.NotEmpty(t, group.AccumulationId)
		require.Equal(t, new(uint64(0)), group.Values[0].Packets)
	}
	for _, group := range idle.Groups[1:] {
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
		require.NotEmpty(t, group.Values)
		require.NotEmpty(t, group.AccumulationId)
		for _, value := range group.Values {
			require.Equal(t, new(uint64(0)), value.Packets)
			require.Equal(t, new(uint64(0)), value.Bytes)
		}
	}
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
	round, err := dataplane.Round(0, 0, frame)
	require.NoError(t, err)
	require.Len(t, round.Drop, 1)
	after := read()
	require.Equal(t, idle.Groups[0].AccumulationId, after.Groups[0].AccumulationId)
	for _, value := range after.Groups[0].Values {
		if value.Metric == "tx" {
			require.Zero(t, value.GetPackets())
			continue
		}
		require.EqualValues(t, 1, value.GetPackets(), value.Metric)
		require.EqualValues(t, len(frame), value.GetBytes(), value.Metric)
	}
	vsPage := func(cursor []byte) *pb.VsStatusPage {
		t.Helper()
		response, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Cursor: cursor, Limit: 1})
		require.NoError(t, err)
		return response.Page
	}
	first := vsPage(nil)
	require.NotEmpty(t, first.End.NextCursor)
	_, err = client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: config.Name, Cursor: first.End.NextCursor})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	for idx := range first.End.NextCursor {
		damaged := append([]byte(nil), first.End.NextCursor...)
		damaged[idx] ^= 1
		_, err = client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Cursor: damaged})
		require.Equal(t, codes.InvalidArgument, status.Code(err), "byte %d", idx)
	}
	_, err = client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: "missing", Cursor: first.End.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Len(t, first.Groups, 2)
	require.EqualValues(t, 1, first.Groups[0].Values[0].GetPackets())
	require.EqualValues(t, len(frame), first.Groups[0].Values[0].GetBytes())
	config.Metadata = new("changed")
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: module.Accepted.Token})
	require.NoError(t, err)
	second := vsPage(first.End.NextCursor)
	require.True(t, second.End.Complete)
	require.Len(t, second.Groups, 1)
	require.NotEqual(t, first.VsState.Publication, second.VsState.Publication)
	require.Equal(t, second.VsState.Publication, second.Groups[0].Provenance)
	require.Equal(t, page.Groups[2].AccumulationId, second.Groups[0].AccumulationId)
	require.NotEqual(t, first.Groups[1].SemanticId, second.Groups[0].SemanticId)
	service.Reals.GetMembers()[0], service.Reals.GetMembers()[1] = service.Reals.GetMembers()[1], service.Reals.GetMembers()[0]
	_, err = client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: created.Accepted.Token})
	require.NoError(t, err)
	_, err = client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Cursor: first.End.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	reordered := vsPage(nil)
	require.Equal(t, first.Groups[1].AccumulationId, reordered.Groups[1].AccumulationId)
	require.Equal(t, first.Groups[0].AccumulationId, reordered.Groups[0].AccumulationId)
	require.EqualValues(t, 1, reordered.Groups[0].Values[0].GetPackets())
}

// Test_L3BModule_SharedVIP verifies that Echo sees only linked services and
// transport traffic selects one exact port on the same address.
func Test_L3BModule_SharedVIP(t *testing.T) {
	dataplane, client := sessionGateway(t)
	ctx := t.Context()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	_, err = client.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(1024))
	reals := service.Reals
	config := &pb.ModuleConfig{Name: "test", Services: &pb.ServiceList{}}
	var refs []*pb.ObjectRef
	var token []byte
	for _, entry := range []struct {
		name      string
		protocol  pb.Transport
		port      uint32
		populated bool
	}{
		{"zero", pb.Transport_TRANSPORT_UDP, 0, false},
		{"tcp", pb.Transport_TRANSPORT_TCP, 80, false},
		{"unlinked", pb.Transport_TRANSPORT_UDP, 81, true},
		{"udp", pb.Transport_TRANSPORT_UDP, 80, true},
	} {
		service.Name, service.Key.Protocol, service.Key.Port = entry.name, entry.protocol.Enum(), &entry.port
		service.Reals = &pb.RealList{}
		if entry.populated {
			service.Reals = reals
		}
		created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
			Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE, entry.name), InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		if entry.name == "unlinked" {
			_, err = client.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequest{Name: entry.name, ExpectedToken: created.Accepted.Token})
			require.NoError(t, err)
			continue
		}
		refs = append(refs, &pb.ObjectRef{Name: entry.name, Incarnation: created.Accepted.Incarnation})
		token = created.Accepted.Token
	}
	config.Services = checkedService(t, client, service.Parent, refs...)
	module, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: prepare(pb.Kind_KIND_MODULE_CONFIG, config.Name)})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	read := func() map[string]uint64 {
		t.Helper()
		response, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: config.Name})
		require.NoError(t, err)
		require.Equal(t, module.Accepted.Token, response.Page.AcceptedToken)
		require.Len(t, response.Page.Groups, 3)
		require.Equal(t, append([]byte("echo:"), 4, 192, 0, 2, 20), response.Page.Groups[2].SemanticId)
		values := map[string]uint64{}
		for _, group := range response.Page.Groups {
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			for _, metric := range group.Values {
				values[metric.Metric] = metric.GetPackets()
			}
		}
		return values
	}
	send := func(protocol layers.IPProtocol, port uint16, reply bool) {
		t.Helper()
		frame := nativeFrame(t, false, protocol, "10.0.0.1", "192.0.2.20", 12345, port)
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		if reply {
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			require.Zero(t, result.Output[0][34])
		} else {
			require.Empty(t, result.Output)
			require.Equal(t, [][]byte{frame}, result.Drop)
		}
	}
	send(layers.IPProtocolICMPv4, 0, true)
	require.EqualValues(t, 1, read()["replied"])
	service.Reals = &pb.RealList{}
	updated, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: token})
	require.NoError(t, err)
	send(layers.IPProtocolICMPv4, 0, false)
	require.EqualValues(t, 1, read()["echo_inactive"])
	service.Reals = reals
	_, err = client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: updated.Accepted.Token})
	require.NoError(t, err)
	send(layers.IPProtocolICMPv4, 0, true)
	require.EqualValues(t, 2, read()["replied"])
	send(layers.IPProtocolUDP, 0, false)
	send(layers.IPProtocolUDP, 80, false)
	send(layers.IPProtocolTCP, 80, false)
	send(layers.IPProtocolUDP, 81, false)
	require.EqualValues(t, 1, read()["no_match"])
	for _, link := range refs {
		observed, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: link.Name})
		require.NoError(t, err)
		require.EqualValues(t, 1, observed.Page.Groups[0].Values[0].GetPackets(), link.Name)
	}
}
