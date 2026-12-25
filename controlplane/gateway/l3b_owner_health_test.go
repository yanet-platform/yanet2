//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"context"
	"crypto/tls"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"errors"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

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

// Test_Gateway_L3BOwnerHealth checks forwarding and expiry after the control plane stops.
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
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	instance := dataplane.Instance()
	require.NoError(t, cpconfig.UpdateModules(instance, nil, cpconfig.WithDelivery(dataplane.Deliver)))
	// The helper's mapping outlives the gateway. Deliver the just-published
	// root through that mapping rather than borrowing a closing owner's alias.
	delivery := cpconfig.WithDelivery(func(_ *layout.DpConfig, generation *layout.CpConfigGen) error {
		current := instance.Cp.CpConfigGen.Load()
		if generation.Verdict.State != layout.CpConfigGenVerdictAccepted {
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
	check := l3b.HealthCheck{ID: "http", Retries: new(uint8(0)), MaxAgeMs: 3000}
	assignment := l3b.HealthAssignment{
		ID: "edge-checks", VS: "edge", Revision: "r1",
		ClockDomain: domain, LeaseMs: 30000, Checks: []l3b.HealthCheck{check},
	}
	authority := tlscert.NewCA(t)
	config := l3b.DefaultConfig()
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
	var aclClient pb.L3BServiceClient
	attach := func(t *testing.T) pb.L3BServiceClient {
		t.Helper()
		config.Health = []l3b.HealthAssignment{assignment}
		service, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(delivery))
		require.NoError(t, err)
		settings := gateway.DefaultConfig()
		settings.Auth = newX509AuthConfig(t, authority)
		settings.Auth.IdentityProviders[0].Path = writeTestFile(t, "identities.yaml", `identities:
  - username: l3b-operator
    groups: [operators]
  - username: acl-operator
    groups: [policy]
`)
		settings.Auth.PermissionsPath = writeTestFile(t, "permissions.yaml", `permissions:
  groups:
    - name: operators
      permissions: ["/*/*"]
    - name: policy
      permissions:
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ApplyServicePolicy"
        - "/controlplane.ynpb.v1.Gateway/ListServices"
`)
		address := startX509Gateway(t, authority, settings, gateway.WithService(service))
		dial := func(name string) pb.L3BServiceClient {
			connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
				RootCAs: authority.Pool(), Certificates: []tls.Certificate{authority.IssueClient(t, name).Certificate}, MinVersion: tls.VersionTLS12,
			})))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, connection.Close()) })
			return registeredL3BClient(t, connection)
		}
		aclClient = dial("acl-operator")
		return dial("l3b-operator")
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
			require.True(t, page.Reals[0].AdminEnabled)
		}
		return page
	}
	sessions := func(t *testing.T) map[uint32]uint64 {
		t.Helper()
		response, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: reference.Name})
		require.NoError(t, err)
		require.True(t, response.Page.Complete)
		result := map[uint32]uint64{}
		for _, record := range response.Page.Records {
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
		require.Equal(t, "192.0.2.1", decoded.NetworkLayer().NetworkFlow().Dst().String())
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
	// The subtest closes its connection, gateway and module before the next packets.
	require.True(t, t.Run("first_owner", func(t *testing.T) {
		client = attach(t)
		permit := func(kind pb.Kind, name string) []byte {
			t.Helper()
			grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
			require.NoError(t, err)
			return grant.Permit
		}
		parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
		require.NoError(t, err)
		_, err = aclClient.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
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
			Config: &pb.ModuleConfig{Name: "test", Services: gatewayLinks(t, client, service.Parent)},
			Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
		})
		require.NoError(t, err)
		healthPipeline(t, dataplane)
		activation := read(t).VsState.HealthActivationId
		_, err = aclClient.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(assignment.ID), ActivationId: activation})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		header := open(t, activation)
		_, err = aclClient.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: header})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		previous = submit(t, header, "initial")
		_, err = aclClient.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: header})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.True(t, packet(t, pinned))
		require.True(t, packet(t, pinned))
		initial = sessions(t)
		require.Len(t, initial, 1)
		require.Greater(t, initial[pinned], previous.Reals[0].GetDeadlineMs())
		installed = instance.Cp.CpConfigGen.Load().Gen
	}))
	require.NotNil(t, previous)
	deadline := previous.Reals[0].GetDeadlineMs()
	require.Less(t, now(t), deadline)
	oldFlow, newFlow := packet(t, pinned), packet(t, 12346)
	require.Less(t, now(t), deadline)
	require.True(t, oldFlow)
	require.True(t, newFlow)

	require.NotContains(t, initial, uint32(12346))

	require.Eventually(t, func() bool {
		current, err := objectshm.MonotonicMillis()
		return err == nil && current >= deadline
	}, 5*time.Second, 2*time.Millisecond)
	require.Less(t, now(t), initial[pinned])
	require.False(t, packet(t, pinned))
	require.False(t, packet(t, 12346))
	require.False(t, packet(t, 12347))

	require.Equal(t, installed, instance.Cp.CpConfigGen.Load().Gen)

}
