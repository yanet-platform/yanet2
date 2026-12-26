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
)

// Test_L3BModule_StatusObservation distinguishes a detached module from an idle participant.
func Test_L3BModule_StatusObservation(t *testing.T) {
	dataplane, client := sessionGateway(t)
	ctx := t.Context()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.KindService, "parent")})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(1024))
	created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{
		Vs: service, Permit: prepare(pb.KindVirtualService, service.Name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRefT{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	config := &pb.ModuleConfigT{Name: "test", Services: checkedService(t, client, service.Parent, ref)}
	module, err := pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{Config: config, Permit: prepare(pb.KindModuleConfig, config.Name)})
	require.NoError(t, err)
	read := func() *pb.PublicationStatusPageT {
		t.Helper()
		result, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: config.Name})
		require.NoError(t, err)
		page := result.Page
		require.True(t, page.End.Complete)
		require.Equal(t, module.Accepted.Token, page.AcceptedToken)
		require.Equal(t, module.Accepted.Incarnation, page.Object.Incarnation)
		return page
	}
	detached := read()
	nativePipeline(t, dataplane)
	idle := read()
	require.Equal(t, pb.AdoptionAdopted, idle.Adoption)
	require.NotEmpty(t, idle.Workers)
	result, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: ref.Name, Incarnation: ref.Incarnation})
	require.NoError(t, err)
	page := result.Page
	require.True(t, page.End.Complete)
	require.True(t, pb.Equal(ref, page.Vs))
	require.True(t, pb.Equal(service.Parent, page.Parent))
	require.Equal(t, created.Accepted.Token, page.AcceptedToken)
	require.Len(t, page.Reals, 2)
	t.Logf("detached=%s workers=%d, attached idle=%s workers=%d, VS groups=%d, module groups=%d", detached.Adoption, len(detached.Workers), idle.Adoption, len(idle.Workers), len(page.Groups), len(idle.Groups))
	t.Run("detached", func(t *testing.T) {
		require.Equal(t, pb.AdoptionNotApplicable, detached.Adoption)
		require.Empty(t, detached.Workers)
	})
	require.Len(t, page.Groups, 3)
	require.Len(t, idle.Groups, 3)
	require.Equal(t, pb.AvailabilityUnavailable, detached.Groups[0].Availability)
	require.Empty(t, detached.Groups[0].Values)
	require.Equal(t, pb.AvailabilityAvailable, idle.Groups[0].Availability)
	require.NotEmpty(t, idle.Groups[0].AccumulationId)
	require.Equal(t, idle.TargetPublication, page.VsState.Publication)
	require.NotEqual(t, detached.TargetPublication, idle.TargetPublication)
	for _, group := range page.Groups {
		require.Equal(t, pb.AvailabilityAvailable, group.Availability)
		require.Equal(t, page.VsState.Publication, group.Provenance)
		require.NotEmpty(t, group.AccumulationId)
		require.Equal(t, new(uint64(0)), group.Values[0].Packets)
	}
	for _, group := range idle.Groups[1:] {
		require.Equal(t, pb.AvailabilityAvailable, group.Availability)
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
			require.Zero(t, pb.Value(value.Packets))
			continue
		}
		require.EqualValues(t, 1, pb.Value(value.Packets), value.Metric)
		require.EqualValues(t, len(frame), pb.Value(value.Bytes), value.Metric)
	}
	vsPage := func(cursor []byte) *pb.VsStatusPageT {
		t.Helper()
		response, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: ref.Name, Cursor: cursor, Limit: 1})
		require.NoError(t, err)
		return response.Page
	}
	first := vsPage(nil)
	require.NotEmpty(t, first.End.NextCursor)
	_, err = pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: config.Name, Cursor: first.End.NextCursor})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	for idx := range first.End.NextCursor {
		damaged := append([]byte(nil), first.End.NextCursor...)
		damaged[idx] ^= 1
		_, err = pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: ref.Name, Cursor: damaged})
		require.Equal(t, codes.InvalidArgument, status.Code(err), "byte %d", idx)
	}
	_, err = pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: "missing", Cursor: first.End.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Len(t, first.Groups, 2)
	require.EqualValues(t, 1, pb.Value(first.Groups[0].Values[0].Packets))
	require.EqualValues(t, len(frame), pb.Value(first.Groups[0].Values[0].Bytes))
	config.Metadata = "changed"
	_, err = pb.Call(ctx, client.UpdateModuleConfig, &pb.UpdateModuleConfigRequestT{Config: config, ExpectedToken: module.Accepted.Token})
	require.NoError(t, err)
	second := vsPage(first.End.NextCursor)
	require.True(t, second.End.Complete)
	require.Len(t, second.Groups, 1)
	require.NotEqual(t, first.VsState.Publication, second.VsState.Publication)
	require.Equal(t, second.VsState.Publication, second.Groups[0].Provenance)
	require.Equal(t, page.Groups[2].AccumulationId, second.Groups[0].AccumulationId)
	require.NotEqual(t, first.Groups[1].SemanticId, second.Groups[0].SemanticId)
	service.Reals.Members[0], service.Reals.Members[1] = service.Reals.Members[1], service.Reals.Members[0]
	_, err = pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: created.Accepted.Token})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: ref.Name, Cursor: first.End.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	reordered := vsPage(nil)
	require.Equal(t, first.Groups[1].AccumulationId, reordered.Groups[1].AccumulationId)
	require.Equal(t, first.Groups[0].AccumulationId, reordered.Groups[0].AccumulationId)
	require.EqualValues(t, 1, pb.Value(reordered.Groups[0].Values[0].Packets))
}

// Test_L3BModule_SharedVIP verifies that Echo sees only linked services and
// transport traffic selects one exact port on the same address.
func Test_L3BModule_SharedVIP(t *testing.T) {
	dataplane, client := sessionGateway(t)
	ctx := t.Context()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.KindService, "parent")})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(1024))
	reals := service.Reals
	config := &pb.ModuleConfigT{Name: "test", Services: &pb.ServiceListT{}}
	var refs []*pb.ObjectRefT
	var token []byte
	for _, entry := range []struct {
		name      string
		protocol  pb.Transport
		port      uint32
		populated bool
	}{
		{"zero", pb.TransportUdp, 0, false},
		{"tcp", pb.TransportTcp, 80, false},
		{"unlinked", pb.TransportUdp, 81, true},
		{"udp", pb.TransportUdp, 80, true},
	} {
		service.Name, service.Key.Protocol, service.Key.Port = entry.name, new(entry.protocol), &entry.port
		service.Reals = &pb.RealListT{}
		if entry.populated {
			service.Reals = reals
		}
		created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{
			Vs: service, Permit: prepare(pb.KindVirtualService, entry.name), InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		if entry.name == "unlinked" {
			_, err = pb.Call(ctx, client.RetireVirtualService, &pb.RetireVirtualServiceRequestT{Name: entry.name, ExpectedToken: created.Accepted.Token})
			require.NoError(t, err)
			continue
		}
		refs = append(refs, &pb.ObjectRefT{Name: entry.name, Incarnation: created.Accepted.Incarnation})
		token = created.Accepted.Token
	}
	config.Services = checkedService(t, client, service.Parent, refs...)
	module, err := pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{Config: config, Permit: prepare(pb.KindModuleConfig, config.Name)})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	read := func() map[string]uint64 {
		t.Helper()
		response, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: config.Name})
		require.NoError(t, err)
		require.Equal(t, module.Accepted.Token, response.Page.AcceptedToken)
		require.Len(t, response.Page.Groups, 3)
		require.Equal(t, append([]byte("echo:"), 4, 192, 0, 2, 20), response.Page.Groups[2].SemanticId)
		values := map[string]uint64{}
		for _, group := range response.Page.Groups {
			require.Equal(t, pb.AvailabilityAvailable, group.Availability)
			for _, metric := range group.Values {
				values[metric.Metric] = pb.Value(metric.Packets)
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
	service.Reals = &pb.RealListT{}
	updated, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: token})
	require.NoError(t, err)
	send(layers.IPProtocolICMPv4, 0, false)
	require.EqualValues(t, 1, read()["echo_inactive"])
	service.Reals = reals
	_, err = pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: updated.Accepted.Token})
	require.NoError(t, err)
	send(layers.IPProtocolICMPv4, 0, true)
	require.EqualValues(t, 2, read()["replied"])
	send(layers.IPProtocolUDP, 0, false)
	send(layers.IPProtocolUDP, 80, false)
	send(layers.IPProtocolTCP, 80, false)
	send(layers.IPProtocolUDP, 81, false)
	require.EqualValues(t, 1, read()["no_match"])
	for _, link := range refs {
		observed, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: link.Name})
		require.NoError(t, err)
		require.EqualValues(t, 1, pb.Value(observed.Page.Groups[0].Values[0].Packets), link.Name)
	}
}
