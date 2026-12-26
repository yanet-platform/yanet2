//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"context"
	"crypto/tls"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_Gateway_L3BHealthExpiry verifies expiry without a new publication.
func Test_Gateway_L3BHealthExpiry(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b", "forward"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(delivery))
	require.NoError(t, err)
	dataplane.BindModule(t, module)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	authority := tlscert.NewCA(t)
	settings := gateway.DefaultConfig()
	settings.Auth = newX509AuthConfig(t, authority)
	address := startX509Gateway(t, authority, settings, gateway.WithService(struct{ gateway.Service }{module}))
	connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs: authority.Pool(), MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{authority.IssueClient(t, "route-operator").Certificate},
	})))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := registeredL3BClient(t, connection)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.GetPermit()
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	_, err = client.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
	require.NoError(t, err)
	members := &pb.RealList{Members: []*pb.Real{{AssignmentId: make([]byte, 32), Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}}}}
	service := &pb.VirtualService{
		Name:            "edge",
		Parent:          &pb.ObjectRef{Name: "parent", Incarnation: parent.GetAccepted().GetIncarnation()},
		Key:             &pb.VsKey{Vip: []byte{192, 0, 2, 20}, Protocol: pb.Transport_TRANSPORT_UDP.Enum(), Port: new(uint32(80))},
		Scheduler:       pb.Scheduler_SCHEDULER_HASH.Enum(),
		SourceBaseIpv4:  []byte{192, 0, 2, 30},
		MaxSessionSlots: new(uint32(1024)),
		Reals:           members,
	}
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.GetAccepted().GetIncarnation()}
	token := created.GetAccepted().GetToken()
	read := func() *pb.VsStatusPage {
		t.Helper()
		result, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Incarnation: ref.Incarnation})
		require.NoError(t, err)
		page := result.GetPage()
		require.Equal(t, token, page.GetAcceptedToken())
		require.True(t, proto.Equal(ref, page.GetVs()))
		return page
	}
	enable := func() *pb.RealRef {
		t.Helper()
		page := read()
		require.Len(t, page.Reals, 1)
		row := page.Reals[0]
		require.False(t, row.AdminEnabled)
		result, err := client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: ref.Name, ExpectedToken: token, Targets: []*pb.SetState{{Real: row.Real, Enabled: new(true)}},
		})
		require.NoError(t, err)
		token = result.GetAccepted().GetToken()
		return row.Real
	}
	real := enable()
	state := func(active bool) *pb.RealRuntime {
		t.Helper()
		page := read()
		require.Len(t, page.Reals, 1)
		row := page.Reals[0]
		require.True(t, proto.Equal(real, row.Real))
		require.True(t, row.AdminEnabled)
		require.Equal(t, &active, row.HealthEligible)
		require.Equal(t, &active, row.EffectiveEnabled)
		require.Equal(t, active, row.GetSelectorWeight() > 0)
		return row
	}
	generation := func() uint64 {
		t.Helper()
		value, err := dataplane.Instance().PublishedGeneration()
		require.NoError(t, err)
		return value
	}
	_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Services: gatewayLinks(t, client, service.Parent)},
		Permit: prepare(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	healthPipeline(t, dataplane)
	packet := func(port layers.UDPPort, forward bool) {
		t.Helper()
		network := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.IPv4(10, 0, 0, 1), DstIP: service.Key.Vip}
		transport := &layers.UDP{SrcPort: port, DstPort: 80}
		require.NoError(t, transport.SetNetworkLayerForChecksum(network))
		buffer := gopacket.NewSerializeBuffer()
		require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
			&layers.Ethernet{SrcMAC: net.HardwareAddr{0, 1, 2, 3, 4, 5}, DstMAC: net.HardwareAddr{6, 7, 8, 9, 10, 11}, EthernetType: layers.EthernetTypeIPv4},
			network, transport, gopacket.Payload("health")))
		result, err := dataplane.Round(0, 0, buffer.Bytes())
		require.NoError(t, err)
		if !forward {
			require.Empty(t, result.Output, "unexpected forwarding on port %d", port)
			require.Len(t, result.Drop, 1)
			return
		}
		require.Empty(t, result.Drop, "unexpected drop on port %d", port)
		require.Len(t, result.Output, 1)
		decoded := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
		require.NotNil(t, decoded.NetworkLayer())
		require.Equal(t, "192.0.2.1", decoded.NetworkLayer().NetworkFlow().Dst().String())
	}
	packet(12345, false)
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	accepted := gatewayBatch(t, client, ref, []uint64{now + 600}, 1)
	applyBatch(t, client, accepted)
	active := state(true)
	installed := generation()
	packet(12345, true)
	sessions, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: ref.Name})
	require.NoError(t, err)
	require.Len(t, sessions.GetPage().GetRecords(), 1)
	pin := sessions.GetPage().GetRecords()[0]
	require.True(t, proto.Equal(real, pin.GetReal()))
	require.EqualValues(t, 12345, pin.GetKey().GetClientPort())
	require.Greater(t, pin.GetExpiresAtMs(), active.GetDeadlineMs())
	// Let the worker retain the enabled generation across the health cutoff.
	require.Eventually(t, func() bool {
		now, err := objectshm.MonotonicMillis()
		return err == nil && now >= active.GetDeadlineMs()
	}, 3*time.Second, 2*time.Millisecond)
	expired := state(false)
	require.Equal(t, active.Publication, expired.Publication)
	now, err = objectshm.MonotonicMillis()
	require.NoError(t, err)
	require.Less(t, now, pin.GetExpiresAtMs())
	packet(12345, false)
	packet(12346, false)
	require.Equal(t, installed, generation())
	t.Logf("ABI %d generation %d: status expired, worker dropped a live UDP pin and a new flow without republication", layout.ModuleABIVersion, installed)
	replay, err := client.BatchUpdateRealServerState(ctx, accepted)
	require.NoError(t, err)
	require.NotNil(t, replay.Results[0].Targets[0].GetConflict())
	packet(12345, false)
	applyBatch(t, client, gatewayBatch(t, client, ref, []uint64{now + 30000}, 1))
	state(true)
	packet(12345, true)
	packet(12346, true)
}

// Route IPv4 through the existing L3B module "test" and back out on "port0".
func healthPipeline(t *testing.T, dataplane *nativetest.Dataplane) {
	t.Helper()
	owner, err := agent.Attach(dataplane.Instance(), "topology", uint64(16*datasize.MB))
	require.NoError(t, err)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	all := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Mode: forwardshm.ModeOut, Src4s: all, Dst4s: all}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{sink}, delivery))
	chain := cpconfig.ChainConfig{Name: "test", Modules: []cpconfig.ChainModuleConfig{{Type: "l3b", Name: "test"}, {Type: "forward", Name: "sink"}}}
	require.NoError(t, cpconfig.UpdateFunctions(owner.Instance, []cpconfig.FunctionConfig{{Name: "test", Chains: []cpconfig.FunctionChainConfig{{Chain: chain, Weight: 1}}}}, delivery))
	require.NoError(t, cpconfig.UpdatePipelines(owner.Instance, []cpconfig.PipelineConfig{{Name: "test", Functions: []string{"test"}}, {Name: "out"}}, delivery))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "test", Weight: 1}}, Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{device}, delivery))
}

// gatewayLinks binds one parent whose membership fits on a single page.
func gatewayLinks(t *testing.T, c pb.L3BServiceClient, parent *pb.ObjectRef) *pb.ServiceList {
	t.Helper()
	r, err := c.ListVirtualServices(t.Context(), &pb.ListVirtualServicesRequest{Parent: parent})
	require.NoError(t, err)
	require.True(t, r.Page.Complete)
	return &pb.ServiceList{Members: []*pb.ServiceBinding{{Service: parent, MembershipRevision: r.Page.MembershipRevision}}}
}

func gatewayBatch(t *testing.T, c pb.L3BServiceClient, ref *pb.ObjectRef, deadlines []uint64, weights ...uint32) *pb.BatchUpdateRealServerStateRequest {
	t.Helper()
	states, err := c.ListRealServerStates(t.Context(), &pb.ListRealServerStatesRequest{Vs: ref})
	require.NoError(t, err)
	for !states.End.Complete {
		require.NotEmpty(t, states.End.NextCursor)
		page, err := c.ListRealServerStates(t.Context(), &pb.ListRealServerStatesRequest{Vs: ref, Cursor: states.End.NextCursor})
		require.NoError(t, err)
		states.States = append(states.States, page.States...)
		states.End = page.End
	}
	require.Len(t, states.States, len(weights))
	group := &pb.BatchUpdateRealServerStateGroup{Vs: ref}
	for i, row := range states.States {
		group.Targets = append(group.Targets, &pb.SetOperationalState{Real: row.Real, AssignmentId: row.AssignmentId, ExpectedToken: row.Token, Sequence: row.Sequence + 1, Enabled: new(deadlines[i] != 0), Weight: &weights[i], ValidUntilMs: &deadlines[i]})
	}
	return &pb.BatchUpdateRealServerStateRequest{Groups: []*pb.BatchUpdateRealServerStateGroup{group}}
}

func applyBatch(t *testing.T, c pb.L3BServiceClient, batch *pb.BatchUpdateRealServerStateRequest) {
	t.Helper()
	result, err := c.BatchUpdateRealServerState(t.Context(), batch)
	require.NoError(t, err)
	require.Len(t, result.Results, 1)
	require.Nil(t, result.Results[0].Error)
	require.Len(t, result.Results[0].Targets, len(batch.Groups[0].Targets))
	for _, target := range result.Results[0].Targets {
		require.NotEmpty(t, target.GetToken())
	}
}
