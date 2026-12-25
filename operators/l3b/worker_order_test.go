//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"net"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_Gateway_L3BWorkerOrder verifies that old flows keep their real on the
// other worker while new flows follow the reversed, equally weighted WRR ring.
func Test_Gateway_L3BWorkerOrder(t *testing.T) {
	fixture := newInventoryGateway(t)
	ctx, client := fixture.ctx, fixture.client
	fixture.publish("A1", "B1")
	fixture.config.Owner = 1
	require.NoError(t, runInventoryFixture(ctx, fixture.config, client))
	page := fixture.read("A1")
	service, _, states, err := pb.DecodeVirtualServiceExport(page.Chunk)
	require.NoError(t, err)
	require.Len(t, states, 2)
	require.Equal(t, []byte{192, 0, 2, 2}, service.Reals.GetMembers()[0].Key.DestinationAddress)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: page.Accepted.Incarnation}
	service.Scheduler = pb.Scheduler_SCHEDULER_WRR.Enum()
	update, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: page.Accepted.Token})
	require.NoError(t, err)
	enabled, err := client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
		Name: ref.Name, ExpectedToken: update.Accepted.Token,
		Targets: []*pb.SetState{{Real: states[0].Real, Enabled: new(true)}},
	})
	require.NoError(t, err)
	weighted, err := client.UpdateRealServerWeight(ctx, &pb.UpdateRealServerWeightRequest{
		Name: ref.Name, ExpectedToken: enabled.Accepted.Token,
		Targets: []*pb.SetWeight{{Real: states[0].Real, Weight: new(uint32(1))}, {Real: states[1].Real, Weight: new(uint32(1))}},
	})
	require.NoError(t, err)
	observed, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Incarnation: ref.Incarnation})
	require.NoError(t, err)
	activation := observed.Page.VsState.HealthActivationId
	stream, err := client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(ref.Name), ActivationId: activation})
	require.NoError(t, err)
	view := &pb.SubmitHealthViewRequest{Context: &pb.HealthContext{AssignmentId: []byte(ref.Name), ActivationId: activation, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte("r1")}}
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	for idx, state := range states {
		view.Checks = append(view.Checks, &pb.CheckerEvidence{Vs: ref, Real: state.Real, CheckerId: []byte("http"), ProbeId: []byte{byte(idx + 1)}, ProbeStartedMs: now, ProbeCompletedMs: now, Success: new(true)})
	}
	_, err = client.SubmitHealthView(ctx, view)
	require.NoError(t, err)
	module := fixture.check()
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: fixtureLinks(t, fixture.client)}, ExpectedToken: module.Token,
	})
	require.NoError(t, err)
	healthPipeline(t, fixture.dataplane)
	fixture.applyACL(t)
	before := fixture.read(ref.Name)
	require.True(t, proto.Equal(weighted.Accepted, before.Accepted))
	packet := func(worker int, port uint16) byte {
		t.Helper()
		ethernet := &layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2}, EthernetType: layers.EthernetTypeIPv4}
		network := &layers.IPv4{Version: 4, TTL: 64, SrcIP: net.IPv4(10, 0, 0, 1), DstIP: net.IPv4(192, 0, 2, 20), Protocol: layers.IPProtocolUDP}
		transport := &layers.UDP{SrcPort: layers.UDPPort(port), DstPort: 801}
		require.NoError(t, transport.SetNetworkLayerForChecksum(network))
		buffer := gopacket.NewSerializeBuffer()
		require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, ethernet, network, transport, gopacket.Payload([]byte("udp"))))
		result, err := fixture.dataplane.Round(worker, 0, buffer.Bytes())
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		require.Equal(t, []byte{192, 0, 2}, result.Output[0][30:33])
		return result.Output[0][33]
	}
	pins := map[uint16]byte{}
	for worker := range 2 {
		for idx := range 2 {
			port := uint16(12000 + worker*2 + idx)
			pins[port] = packet(worker, port)
			// F12 advances the cursor before selecting the slot.
			require.Equal(t, byte(1+idx), pins[port])
		}
	}
	service.Reals.GetMembers()[0], service.Reals.GetMembers()[1] = service.Reals.GetMembers()[1], service.Reals.GetMembers()[0]
	change := &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: before.Accepted.Token}
	replaced, err := client.UpdateVirtualService(ctx, change)
	require.NoError(t, err)
	_, err = client.UpdateVirtualService(ctx, change)
	require.Equal(t, codes.Aborted, status.Code(err))
	change.ExpectedToken = replaced.Accepted.Token
	replayed, err := client.UpdateVirtualService(ctx, change)
	require.NoError(t, err)
	require.True(t, proto.Equal(replaced.Accepted, replayed.Accepted))
	for worker := range 2 {
		for idx := range 2 {
			port := uint16(12000 + worker*2 + idx)
			require.Equal(t, pins[port], packet(1-worker, port))
			pins[port+100] = packet(worker, port+100)
			require.Equal(t, byte(2-idx), pins[port+100])
		}
	}
	sessions, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: ref.Name})
	require.NoError(t, err)
	require.Len(t, sessions.Page.Records, len(pins))
	for _, record := range sessions.Page.Records {
		port := uint16(record.Key.GetClientPort())
		require.Contains(t, pins, port)
		require.True(t, proto.Equal(states[pins[port]-1].Real, record.Real))
		delete(pins, port)
	}
	require.Empty(t, pins)

	// An address reused after growth must not revive its former back-layer pins.
	grown, err := client.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequest{
		Name: ref.Name, ExpectedToken: replayed.Accepted.Token, NewSlots: new(uint32(128)),
	})
	require.NoError(t, err)
	members := service.Reals.GetMembers()
	service.Reals = &pb.RealList{Members: members[:1]}
	change.ExpectedToken = grown.Accepted.Token
	removed, err := client.UpdateVirtualService(ctx, change)
	require.NoError(t, err)
	service.Reals = &pb.RealList{Members: members}
	members[1].InitialWeight = nil
	change.ExpectedToken = removed.Accepted.Token
	added, err := client.UpdateVirtualService(ctx, change)
	require.NoError(t, err)
	_, _, fresh, err := pb.DecodeVirtualServiceExport(fixture.read(ref.Name).Chunk)
	require.NoError(t, err)
	require.Len(t, fresh, 2)
	require.True(t, proto.Equal(states[0].Real, fresh[0].Real))
	require.NotEqual(t, states[1].Real.Incarnation, fresh[1].Real.Incarnation)
	require.False(t, *fresh[1].AdminEnabled)
	observed, err = client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Incarnation: ref.Incarnation})
	require.NoError(t, err)
	view.Context.ActivationId = observed.Page.VsState.HealthActivationId
	stream, err = client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(ref.Name), ActivationId: view.Context.ActivationId})
	require.NoError(t, err)
	view.Context.StreamId = stream.StreamId
	now, err = objectshm.MonotonicMillis()
	require.NoError(t, err)
	for idx, evidence := range view.Checks {
		evidence.Real = fresh[idx].Real
		evidence.ProbeId = []byte{2, byte(idx + 1)}
		evidence.ProbeStartedMs, evidence.ProbeCompletedMs = now, now
	}
	_, err = client.SubmitHealthView(ctx, view)
	require.NoError(t, err)
	require.Equal(t, byte(1), packet(1, 12001))
	enabled, err = client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
		Name: ref.Name, ExpectedToken: added.Accepted.Token,
		Targets: []*pb.SetState{{Real: fresh[1].Real, Enabled: new(true)}},
	})
	require.NoError(t, err)
	_, err = client.UpdateRealServerWeight(ctx, &pb.UpdateRealServerWeightRequest{
		Name: ref.Name, ExpectedToken: enabled.Accepted.Token,
		Targets: []*pb.SetWeight{{Real: fresh[0].Real, Weight: new(uint32(0))}},
	})
	require.NoError(t, err)
	require.Equal(t, byte(1), packet(0, 12001))
	require.Equal(t, byte(2), packet(0, 12003))
	sessions, err = client.ListSessions(ctx, &pb.ListSessionsRequest{Name: ref.Name})
	require.NoError(t, err)
	require.True(t, sessions.Page.Complete)
	front := map[uint32]*pb.RealRef{12001: fresh[0].Real, 12003: fresh[1].Real}
	for _, record := range sessions.Page.Records {
		if record.LayerRole == pb.LayerRole_LAYER_ROLE_FRONT {
			port := record.Key.GetClientPort()
			require.True(t, proto.Equal(front[port], record.Real))
			delete(front, port)
		}
	}
	require.Empty(t, front)
}
