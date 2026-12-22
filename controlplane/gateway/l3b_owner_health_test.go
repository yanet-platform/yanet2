//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// registeredL3BClient waits for the in-process backend, since the gateway
// can accept connections before the service registers.
func registeredL3BClient(t *testing.T, connection *grpc.ClientConn) pb.L3BServiceClient {
	t.Helper()

	discovery := ynpb.NewGatewayClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.Eventually(t, func() bool {
		response, err := discovery.ListServices(ctx, &ynpb.ListServicesRequest{})
		if err != nil {
			return false
		}
		service, found := findRegisteredService(response, pb.L3BService_ServiceDesc.ServiceName)
		return found && service.GetKind() == ynpb.BackendKind_BACKEND_KIND_IN_PROCESS
	}, 5*time.Second, 10*time.Millisecond, "gateway did not register L3B")
	return pb.NewL3BServiceClient(connection)
}

// Test_Gateway_L3BOwnerHealth checks the worker cutoff across a clean owner restart.
func Test_Gateway_L3BOwnerHealth(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     1,
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b", "forward"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	instance := dataplane.Instance()
	require.NoError(t, cpconfig.UpdateModules(instance, nil, cpconfig.WithDelivery(dataplane.Deliver)))
	// The helper's mapping outlives both gateways. Deliver the just-published
	// root through that mapping rather than borrowing a closing owner's alias.
	delivery := cpconfig.WithDelivery(func(_ *layout.DpConfig, generation *layout.CpConfigGen) error {
		current := instance.Cp.CpConfigGen.Load()
		if generation.Verdict.State == layout.CpConfigGenVerdictPending {
			current = instance.Cp.Proposal.Load()
		}
		if current == nil || current.Gen != generation.Gen {
			err := errors.New("unexpected generation during synchronous delivery")
			t.Error(err)
			return err
		}
		return dataplane.Deliver(instance.Dp, current)
	})
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	check := l3b.HealthCheck{Address: "192.0.2.1", ID: "http", Retries: new(uint8(0)), MaxAgeMs: 3000}
	assignment := l3b.HealthAssignment{
		ID: "edge-checks", VS: "edge", Revision: "r1",
		ClockDomain: domain, LeaseMs: 30000, Checks: []l3b.HealthCheck{check},
	}
	authority := tlscert.NewCA(t)
	certificate := authority.IssueClient(t, "route-operator").Certificate
	attach := func(t *testing.T) pb.L3BServiceClient {
		t.Helper()
		config := l3b.DefaultConfig()
		config.InstanceID = xcfg.NewRequired(uint32(0))
		config.MemoryPath = xcfg.MustNonEmptyString(files[0])
		config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
		config.Health = []l3b.HealthAssignment{assignment}
		module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(delivery))
		require.NoError(t, err)
		settings := gateway.DefaultConfig()
		settings.Auth = newX509AuthConfig(t, authority)
		address := startX509Gateway(t, authority, settings, gateway.WithService(module))
		connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			RootCAs: authority.Pool(), Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12,
		})))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, connection.Close()) })
		return registeredL3BClient(t, connection)
	}
	now := func(t *testing.T) uint64 {
		t.Helper()
		value, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		return value
	}
	var client pb.L3BServiceClient
	var reference *pb.ObjectRef
	var real *pb.RealRef
	read := func(t *testing.T) *pb.VsStatusPage {
		t.Helper()
		response, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: reference.Name, Incarnation: reference.Incarnation})
		require.NoError(t, err)
		page := response.Page
		require.True(t, proto.Equal(reference, page.Vs))
		require.Len(t, page.Reals, 1)
		if real != nil {
			require.True(t, proto.Equal(real, page.Reals[0].Real))
			require.Equal(t, new(true), page.Reals[0].AdminEnabled)
		}
		return page
	}
	sessions := func(t *testing.T) map[uint32]uint64 {
		t.Helper()
		response, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: reference.Name})
		require.NoError(t, err)
		require.True(t, response.Page.End.Complete)
		result := map[uint32]uint64{}
		for _, record := range response.Page.Batches[0].Records {
			port := record.Key.GetClientPort()
			require.NotContains(t, result, port)
			require.True(t, proto.Equal(real, record.Real))
			result[port] = record.GetExpiresAtMs()
		}
		return result
	}
	packet := func(t *testing.T, port layers.UDPPort) bool {
		t.Helper()
		network := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.IPv4(10, 0, 0, 1), DstIP: net.IPv4(192, 0, 2, 20)}
		transport := &layers.UDP{SrcPort: port, DstPort: 80}
		require.NoError(t, transport.SetNetworkLayerForChecksum(network))
		buffer := gopacket.NewSerializeBuffer()
		require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
			&layers.Ethernet{SrcMAC: net.HardwareAddr{0, 1, 2, 3, 4, 5}, DstMAC: net.HardwareAddr{6, 7, 8, 9, 10, 11}, EthernetType: layers.EthernetTypeIPv4},
			network, transport, gopacket.Payload("restart")))
		result, err := dataplane.Round(0, 0, buffer.Bytes())
		require.NoError(t, err)
		require.Equal(t, 1, len(result.Output)+len(result.Drop))
		if len(result.Output) == 0 {
			return false
		}
		decoded := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
		require.NotNil(t, decoded.NetworkLayer())
		require.Equal(t, check.Address, decoded.NetworkLayer().NetworkFlow().Dst().String())
		return true
	}
	open := func(t *testing.T, activation []byte) *pb.HealthContext {
		t.Helper()
		stream, err := client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(assignment.ID), ActivationId: activation})
		require.NoError(t, err)
		return &pb.HealthContext{AssignmentId: []byte(assignment.ID), ActivationId: activation, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte(assignment.Revision)}
	}
	submit := func(t *testing.T, header *pb.HealthContext, id string) *pb.VsStatusPage {
		t.Helper()
		started := now(t)
		_, err := client.SubmitHealthView(ctx, &pb.SubmitHealthViewRequest{Context: header, Checks: []*pb.CheckerEvidence{{
			Vs: reference, Real: real, CheckerId: []byte(check.ID), ProbeId: []byte(id),
			ProbeStartedMs: started, ProbeCompletedMs: started, Success: new(true),
		}}})
		require.NoError(t, err)
		page := read(t)
		require.True(t, page.Reals[0].GetHealthEligible())
		require.Equal(t, started+uint64(check.MaxAgeMs), page.Reals[0].GetDeadlineMs())
		return page
	}
	const pinned = 12345
	var previous *pb.VsStatusPage
	var initial map[uint32]uint64
	var installed uint64
	// The subtest closes its connection, gateway and module before reattachment.
	require.True(t, t.Run("first_owner", func(t *testing.T) {
		client = attach(t)
		permit := func(kind pb.Kind, name string) []byte {
			t.Helper()
			grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
			require.NoError(t, err)
			return grant.Permit
		}
		parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
		require.NoError(t, err)
		service := &pb.VirtualService{
			Name:            assignment.VS,
			Parent:          &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation},
			Key:             &pb.VsKey{Vip: []byte{192, 0, 2, 20}, Protocol: pb.Transport_TRANSPORT_UDP.Enum(), Port: new(uint32(80))},
			Scheduler:       pb.Scheduler_SCHEDULER_HASH.Enum(),
			SourceBaseIpv4:  []byte{192, 0, 2, 30},
			MaxSessionSlots: new(uint32(1024)),
			Reals:           &pb.RealList{Members: []*pb.Real{{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}}}},
		}
		created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
			Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name), InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		reference = &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
		real = read(t).Reals[0].Real
		_, err = client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: service.Name, ExpectedToken: created.Accepted.Token, Targets: []*pb.SetState{{Real: real, Enabled: new(true)}},
		})
		require.NoError(t, err)
		_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{Members: []*pb.ObjectRef{reference}}},
			Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
		})
		require.NoError(t, err)
		healthPipeline(t, dataplane)
		previous = submit(t, open(t, read(t).VsState.HealthActivationId), "initial")
		require.True(t, packet(t, pinned))
		initial = sessions(t)
		require.Len(t, initial, 1)
		require.Greater(t, initial[pinned], previous.Reals[0].GetDeadlineMs())
		installed = instance.Cp.CpConfigGen.Load().Gen
	}))
	require.NotNil(t, previous)
	client = attach(t)
	recovered := read(t)
	require.NotEqual(t, previous.AcceptedToken, recovered.AcceptedToken)
	require.NotEmpty(t, recovered.VsState.HealthActivationId)
	require.NotEqual(t, previous.VsState.HealthActivationId, recovered.VsState.HealthActivationId)
	require.Equal(t, new(false), recovered.Reals[0].HealthEligible)
	require.Equal(t, new(false), recovered.Reals[0].EffectiveEnabled)
	require.Equal(t, previous.VsState.Publication, recovered.VsState.Publication)
	require.Equal(t, initial, sessions(t))
	_, err = client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(assignment.ID), ActivationId: previous.VsState.HealthActivationId})
	require.Equal(t, codes.Aborted, status.Code(err))
	deadline := previous.Reals[0].GetDeadlineMs()
	require.Less(t, now(t), deadline)
	oldFlow, newFlow := packet(t, pinned), packet(t, 12346)
	require.Less(t, now(t), deadline, "restart missed the retained descriptor window")
	t.Logf("before cutoff: recovered health=%t, forwarded pinned=%t new=%t", recovered.Reals[0].GetHealthEligible(), oldFlow, newFlow)
	require.False(t, oldFlow)
	require.False(t, newFlow)
	before := sessions(t)
	require.Equal(t, initial, before)
	cutoff := func(deadline uint64, generation uint64, publication []byte, freshPort layers.UDPPort) {
		t.Helper()
		records := sessions(t)
		require.NotContains(t, records, uint32(freshPort))
		require.Eventually(t, func() bool {
			current, err := objectshm.MonotonicMillis()
			return err == nil && current >= deadline
		}, 5*time.Second, 2*time.Millisecond)
		require.Less(t, now(t), records[pinned])
		require.False(t, packet(t, pinned))
		require.False(t, packet(t, freshPort))
		require.Equal(t, records, sessions(t))
		page := read(t)
		require.Equal(t, new(false), page.Reals[0].HealthEligible)
		require.Equal(t, new(false), page.Reals[0].EffectiveEnabled)
		require.Equal(t, recovered.AcceptedToken, page.AcceptedToken)
		require.Equal(t, publication, page.VsState.Publication)
		require.Equal(t, generation, instance.Cp.CpConfigGen.Load().Gen)
	}
	cutoff(deadline, installed, previous.VsState.Publication, 12347)
	header := open(t, recovered.VsState.HealthActivationId)
	disabled := read(t)
	require.Equal(t, new(false), disabled.Reals[0].HealthEligible)
	require.Equal(t, recovered.AcceptedToken, disabled.AcceptedToken)
	require.False(t, packet(t, pinned))
	require.False(t, packet(t, 12348))
	require.Equal(t, before, sessions(t))
	fresh := submit(t, header, "fresh")
	require.NotEqual(t, disabled.VsState.Publication, fresh.VsState.Publication)
	require.Equal(t, recovered.AcceptedToken, fresh.AcceptedToken)
	installed = instance.Cp.CpConfigGen.Load().Gen
	require.True(t, packet(t, pinned))
	require.True(t, packet(t, 12348))
	require.Less(t, now(t), fresh.Reals[0].GetDeadlineMs())
	after := sessions(t)
	require.Len(t, after, len(before)+1)
	require.Greater(t, after[pinned], before[pinned])
	require.Greater(t, after[12348], fresh.Reals[0].GetDeadlineMs())
	cutoff(fresh.Reals[0].GetDeadlineMs(), installed, fresh.VsState.Publication, 12349)

	// Each configuration is immutable for one attachment, even when returning to the original settings.
	history := []*pb.HealthContext{header}
	original := assignment.ID
	for _, step := range []struct {
		name, id string
		age      uint32
	}{
		{"shorter_age", original, 1500},
		{"original_age", original, 3000},
		{"new_assignment", "other-checks", 3000},
		{"original_assignment", original, 3000},
	} {
		require.True(t, t.Run(step.name, func(t *testing.T) {
			assignment.ID, check.MaxAgeMs = step.id, step.age
			assignment.Checks = []l3b.HealthCheck{check}
			client = attach(t)
			page := read(t)
			activation := page.VsState.HealthActivationId
			require.NotEmpty(t, activation)
			require.Equal(t, new(false), page.Reals[0].HealthEligible)
			require.False(t, packet(t, pinned))
			for _, prior := range history {
				require.NotEqual(t, prior.ActivationId, activation)
				_, err := client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(step.id), ActivationId: prior.ActivationId})
				require.Equal(t, codes.Aborted, status.Code(err), "%v", err)
			}
			header := open(t, activation)
			accepted := submit(t, header, step.name)
			for _, prior := range history {
				require.NotEqual(t, prior.StreamId, header.StreamId)
				next := proto.CloneOf(prior)
				next.Seq++
				_, err := client.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: next})
				want := codes.Aborted
				if string(prior.AssignmentId) != step.id {
					want = codes.PermissionDenied
				}
				require.Equal(t, want, status.Code(err), "%v", err)
			}
			current := read(t)
			require.Equal(t, accepted.VsState.Publication, current.VsState.Publication)
			require.Equal(t, accepted.Reals[0].GetDeadlineMs(), current.Reals[0].GetDeadlineMs())
			require.True(t, packet(t, pinned))
			history = append(history, header)
		}))
	}
}
