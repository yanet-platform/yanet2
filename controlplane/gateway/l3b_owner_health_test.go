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

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// registeredL3BClient waits for the in-process backend, since the gateway
// can accept connections before the service registers.
func registeredL3BClient(t *testing.T, connection *grpc.ClientConn) *pb.L3bServiceClient {
	t.Helper()

	discovery := ynfb.NewGatewayClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.Eventually(t, func() bool {
		response, err := discovery.ListServices(ctx, ynfb.NewListServicesRequest())
		if err != nil {
			return false
		}
		service, found := findRegisteredService(response, pb.L3bService_ServiceDesc.ServiceName)
		return found && service.Kind == ynfb.BackendKindBACKEND_KIND_IN_PROCESS
	}, 5*time.Second, 10*time.Millisecond, "gateway did not register L3B")
	return pb.NewL3bServiceClient(connection)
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
	authority := tlscert.NewCA(t)
	config := l3b.DefaultConfig()
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
	var aclClient *pb.L3bServiceClient
	attach := func(t *testing.T) *pb.L3bServiceClient {
		t.Helper()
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
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ApplyServicePolicy"
        - "/controlplane.ynfb.v1.Gateway/ListServices"
`)
		address := startX509Gateway(t, authority, settings, gateway.WithService(service))
		dial := func(name string) *pb.L3bServiceClient {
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
	var client *pb.L3bServiceClient
	var reference *pb.ObjectRefT
	var real *pb.RealRefT
	read := func(t *testing.T) *pb.VsStatusPageT {
		t.Helper()
		response, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: reference.Name, Incarnation: reference.Incarnation})
		require.NoError(t, err)
		page := response.Page
		require.True(t, pb.Equal(reference, page.Vs))
		require.Len(t, page.Reals, 1)
		if real != nil {
			require.True(t, pb.Equal(real, page.Reals[0].Real))
			require.True(t, page.Reals[0].AdminEnabled)
		}
		return page
	}
	sessions := func(t *testing.T) map[uint32]uint64 {
		t.Helper()
		response, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: reference.Name})
		require.NoError(t, err)
		require.True(t, response.Page.Complete)
		result := map[uint32]uint64{}
		for _, record := range response.Page.Records {
			port := pb.Value(record.Key.ClientPort)
			require.NotContains(t, result, port)
			require.True(t, pb.Equal(real, record.Real))
			result[port] = record.ExpiresAtMs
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
	const pinned = 12345
	const workerStart = 4_000_000_000_000
	require.NoError(t, dataplane.SetTime(time.UnixMilli(workerStart)))
	var previous *pb.VsStatusPageT
	var initial map[uint32]uint64
	var installed uint64
	// The subtest closes its connection, gateway and module before the next packets.
	require.True(t, t.Run("first_owner", func(t *testing.T) {
		client = attach(t)
		permit := func(kind pb.Kind, name string) []byte {
			t.Helper()
			grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
			require.NoError(t, err)
			return grant.Permit
		}
		parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.KindService, "parent")})
		require.NoError(t, err)
		_, err = pb.Call(ctx, aclClient.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
		require.NoError(t, err)
		service := &pb.VirtualServiceT{
			Name:            "edge",
			Parent:          &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation},
			Key:             &pb.VsKeyT{Vip: []byte{192, 0, 2, 20}, Protocol: new(pb.TransportUdp), Port: new(uint32(80))},
			Scheduler:       new(pb.SchedulerHash),
			SourceBaseIpv4:  []byte{192, 0, 2, 30},
			MaxSessionSlots: new(uint32(1024)),
			Reals:           &pb.RealListT{Members: []*pb.RealT{{AssignmentId: make([]byte, 32), Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 1}}}}},
		}
		created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{
			Vs: service, Permit: permit(pb.KindVirtualService, service.Name), InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		reference = &pb.ObjectRefT{Name: service.Name, Incarnation: created.Accepted.Incarnation}
		real = read(t).Reals[0].Real
		_, err = pb.Call(ctx, client.UpdateRealServerState, &pb.UpdateRealServerStateRequestT{
			Name: service.Name, ExpectedToken: created.Accepted.Token, Targets: []*pb.SetStateT{{Real: real, Enabled: new(true)}},
		})
		require.NoError(t, err)
		_, err = pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{
			Config: &pb.ModuleConfigT{Name: "test", Services: gatewayLinks(t, client, service.Parent)},
			Permit: permit(pb.KindModuleConfig, "test"),
		})
		require.NoError(t, err)
		healthPipeline(t, dataplane)
		deadline := now(t) + 3000
		batch := gatewayBatch(t, client, reference, []uint64{deadline}, 1)
		_, err = pb.Call(ctx, aclClient.BatchUpdateRealServerState, batch)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = pb.Call(ctx, aclClient.ListRealServerStates, &pb.ListRealServerStatesRequestT{Vs: reference})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		applyBatch(t, client, batch)
		previous = read(t)
		require.True(t, pb.Value(previous.Reals[0].HealthEligible))
		require.Equal(t, deadline, pb.Value(previous.Reals[0].DeadlineMs))
		require.True(t, packet(t, pinned))
		require.True(t, packet(t, pinned))
		initial = sessions(t)
		require.Len(t, initial, 1)
		require.Greater(t, initial[pinned], uint64(workerStart+3000))
		installed = instance.Cp.CpConfigGen.Load().Gen
	}))
	require.NotNil(t, previous)
	deadline := pb.Value(previous.Reals[0].DeadlineMs)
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
	require.NoError(t, dataplane.SetTime(time.UnixMilli(workerStart+3000)))
	require.False(t, packet(t, pinned))
	require.False(t, packet(t, 12346))
	require.False(t, packet(t, 12347))

	require.Equal(t, installed, instance.Cp.CpConfigGen.Load().Gen)

}
