//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"context"
	"crypto/tls"
	"net"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_Gateway_L3BHealthExpiry verifies expiry without a new publication.
func Test_Gateway_L3BHealthExpiry(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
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
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.KindService, "parent")})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)
	members := &pb.RealListT{Members: []*pb.RealT{{AssignmentId: make([]byte, 32), Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 1}}}}}
	service := &pb.VirtualServiceT{
		Name:            "edge",
		Parent:          &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation},
		Key:             &pb.VsKeyT{Vip: []byte{192, 0, 2, 20}, Protocol: new(pb.TransportUdp), Port: new(uint32(80))},
		Scheduler:       new(pb.SchedulerHash),
		SourceBaseIpv4:  []byte{192, 0, 2, 30},
		MaxSessionSlots: new(uint32(1024)),
		Reals:           members,
	}
	created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{
		Vs: service, Permit: prepare(pb.KindVirtualService, service.Name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRefT{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	token := created.Accepted.Token
	read := func() *pb.VsStatusPageT {
		t.Helper()
		result, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: ref.Name, Incarnation: ref.Incarnation})
		require.NoError(t, err)
		page := result.Page
		require.Equal(t, token, page.AcceptedToken)
		require.True(t, pb.Equal(ref, page.Vs))
		return page
	}
	setAdmin := func(enabled bool) {
		t.Helper()
		page := read()
		require.Len(t, page.Reals, 1)
		row := page.Reals[0]
		require.NotEqual(t, enabled, row.AdminEnabled)
		result, err := pb.Call(ctx, client.UpdateRealServerState, &pb.UpdateRealServerStateRequestT{
			Name: ref.Name, ExpectedToken: token, Targets: []*pb.SetStateT{{Real: row.Real, Enabled: &enabled}},
		})
		require.NoError(t, err)
		token = result.Accepted.Token
	}
	page := read()
	require.Len(t, page.Reals, 1)
	real := page.Reals[0].Real
	rawDeadline := func() uint64 {
		t.Helper()
		result, err := pb.Call(ctx, client.ListRealServerStates, &pb.ListRealServerStatesRequestT{Vs: ref})
		require.NoError(t, err)
		require.Len(t, result.States, 1)
		require.True(t, pb.Equal(real, result.States[0].Real))
		return result.States[0].ValidUntilMs
	}
	state := func(active bool) *pb.RealRuntimeT {
		t.Helper()
		page := read()
		require.Len(t, page.Reals, 1)
		row := page.Reals[0]
		require.True(t, pb.Equal(real, row.Real))
		require.True(t, row.AdminEnabled)
		require.Equal(t, &active, row.HealthEligible)
		require.Equal(t, &active, row.EffectiveEnabled)
		require.NotNil(t, row.SelectorWeight)
		require.Equal(t, active, pb.Value(row.SelectorWeight) > 0)
		require.Equal(t, active, row.DeadlineMs != nil)
		return row
	}
	generation := func() uint64 {
		t.Helper()
		value, err := dataplane.Instance().PublishedGeneration()
		require.NoError(t, err)
		return value
	}
	_, err = pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{
		Config: &pb.ModuleConfigT{Name: "test", Services: gatewayLinks(t, client, service.Parent)},
		Permit: prepare(pb.KindModuleConfig, "test"),
	})
	require.NoError(t, err)
	healthPipeline(t, dataplane)
	expectedDestination := "192.0.2.1"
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
		require.Equal(t, expectedDestination, decoded.NetworkLayer().NetworkFlow().Dst().String())
	}
	const workerStart = 4_000_000_000_000
	require.NoError(t, dataplane.SetTime(time.UnixMilli(workerStart)))
	packet(12345, false)
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	accepted := gatewayBatch(t, client, ref, []uint64{now + 600}, 1)
	applyBatch(t, client, accepted)
	after, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	require.Less(t, after, now+600)
	// Accept while admin is off. BOOTTIME expires before enablement, but
	// the worker has not advanced since the original conversion.
	disabled := read().Reals[0]
	require.False(t, disabled.AdminEnabled)
	require.Equal(t, new(true), disabled.HealthEligible)
	require.Equal(t, new(false), disabled.EffectiveEnabled)
	require.Equal(t, new(uint32(0)), disabled.SelectorWeight)
	require.Equal(t, now+600, pb.Value(disabled.DeadlineMs))
	require.Eventually(t, func() bool {
		current, err := objectshm.MonotonicMillis()
		return err == nil && current >= now+600
	}, 3*time.Second, 2*time.Millisecond)
	setAdmin(true)
	active := state(true)
	installed := generation()
	packet(12345, true)
	sessions, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: ref.Name})
	require.NoError(t, err)
	require.Len(t, sessions.Page.Records, 1)
	pin := sessions.Page.Records[0]
	require.True(t, pb.Equal(real, pin.Real))
	require.EqualValues(t, 12345, pb.Value(pin.Key.ClientPort))
	require.EqualValues(t, workerStart, sessions.Page.NowMs)
	require.Equal(t, now+600, pb.Value(active.DeadlineMs))
	workerDeadline := func(wantRing ...uint32) uint64 {
		t.Helper()
		gen, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer gen.Release()
		for _, entry := range gen.Objects() {
			if entry.Type == objectshm.SessionTableObjectType {
				vs := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(gen.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)))
				if wantRing != nil {
					ring := &vs.VirtualService.RealRing
					require.EqualValues(t, len(wantRing), ring.Count)
					require.Equal(t, wantRing, unsafe.Slice(ring.ServerIndexes.Get(), ring.Count))
				}
				return vs.VirtualService.RealServers.Get().EligibleUntilMs
			}
		}
		t.Fatal("missing service descriptor")
		return 0
	}
	cutoff := workerDeadline()
	require.GreaterOrEqual(t, cutoff, workerStart+(now+600-after))
	require.LessOrEqual(t, cutoff, uint64(workerStart+600))
	require.Greater(t, pin.ExpiresAtMs, cutoff)
	// Let the worker retain the enabled generation across the health cutoff.
	require.NoError(t, dataplane.SetTime(time.UnixMilli(int64(cutoff-1))))
	require.Equal(t, active.Publication, state(true).Publication)
	packet(12345, true)
	require.NoError(t, dataplane.SetTime(time.UnixMilli(int64(cutoff))))
	expired := state(false)
	require.Equal(t, active.Publication, expired.Publication)
	require.Equal(t, now+600, rawDeadline())
	packet(12345, false)
	packet(12346, false)
	require.Equal(t, installed, generation())
	t.Logf("ABI %d generation %d: status expired, worker dropped a live UDP pin and a new flow without republication", layout.ModuleABIVersion, installed)
	replay, err := pb.Call(ctx, client.BatchUpdateRealServerState, accepted)
	require.NoError(t, err)
	require.NotNil(t, replay.Results[0].Targets[0].Conflict)
	packet(12345, false)
	applyBatch(t, client, gatewayBatch(t, client, ref, []uint64{now + 30000}, 1))
	state(true)
	packet(12345, true)
	packet(12346, true)

	// Advance only the worker past the renewed lease, then rebuild the VS
	// while the same operational evidence is still live on the operator clock.
	renewed := workerDeadline()
	require.Greater(t, renewed, cutoff)
	setAdmin(false)
	require.Equal(t, new(true), read().Reals[0].HealthEligible)
	require.NoError(t, dataplane.SetTime(time.UnixMilli(int64(renewed))))
	setAdmin(true)
	current, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	require.Less(t, current, now+30000)
	require.Equal(t, renewed, workerDeadline())
	state(false)
	packet(12345, false)
	packet(12347, false)
	before := generation()
	service.Metadata = "republished"
	replaced, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{
		Vs: service, ExpectedToken: token,
	})
	require.NoError(t, err)
	require.NotEqual(t, before, generation())
	token = replaced.Accepted.Token
	state(false)
	require.Equal(t, now+30000, rawDeadline())
	require.Equal(t, renewed, workerDeadline())
	packet(12345, false)
	packet(12347, false)

	// A weight-only update rotates the CAS token without renewing health.
	applyBatch(t, client, gatewayBatch(t, client, ref, []uint64{now + 30000}, 2))
	weighted := state(false)
	require.EqualValues(t, 2, weighted.ConfiguredWeight)
	require.Equal(t, now+30000, rawDeadline())
	require.Equal(t, renewed, workerDeadline())
	packet(12345, false)
	packet(12347, false)

	applyBatch(t, client, gatewayBatch(t, client, ref, []uint64{now + 60000}, 2))
	require.Greater(t, workerDeadline(), renewed)
	packet(12345, true)
	packet(12347, true)

	applyBatch(t, client, gatewayBatch(t, client, ref, []uint64{1}, 2))
	require.EqualValues(t, 1, rawDeadline())
	require.Zero(t, workerDeadline())
	state(false)

	// Rebuild at the first worker cutoff while both operator leases are live.
	service.Reals.Members = append(service.Reals.Members, &pb.RealT{
		AssignmentId: make([]byte, 32), InitialAdminEnabled: new(true),
		Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 2}},
	})
	replaced, err = pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{
		Vs: service, ExpectedToken: token,
	})
	require.NoError(t, err)
	token = replaced.Accepted.Token
	deadlines := []uint64{now + 60000, now + 120000}
	applyBatch(t, client, gatewayBatch(t, client, ref, deadlines, 2, 1))
	boundary := workerDeadline(0, 0, 1)
	require.NoError(t, dataplane.SetTime(time.UnixMilli(int64(boundary))))
	applyBatch(t, client, gatewayBatch(t, client, ref, deadlines, 2, 1))
	rows := read().Reals
	require.Len(t, rows, 2)
	require.EqualValues(t, 2, rows[0].ConfiguredWeight)
	for idx, row := range rows {
		require.Equal(t, new(idx == 1), row.HealthEligible)
		require.Equal(t, new(idx == 1), row.EffectiveEnabled)
		require.Equal(t, new(uint32(idx)), row.SelectorWeight)
	}
	require.Nil(t, rows[0].DeadlineMs)
	require.Equal(t, deadlines[1], pb.Value(rows[1].DeadlineMs))
	require.Equal(t, boundary, workerDeadline(1))
	expectedDestination = "192.0.2.2"
	packet(12348, true)

	service.Reals.Members[1].AssignmentId[0] = 1
	replaced, err = pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{
		Vs: service, ExpectedToken: token,
	})
	require.NoError(t, err)
	token = replaced.Accepted.Token
	reassigned := read().Reals
	require.Len(t, reassigned, 2)
	require.True(t, pb.Equal(rows[1].Real, reassigned[1].Real))
	require.True(t, reassigned[1].AdminEnabled)
	require.Equal(t, new(false), reassigned[1].HealthEligible)
	require.Equal(t, new(false), reassigned[1].EffectiveEnabled)
	require.Equal(t, new(uint32(0)), reassigned[1].SelectorWeight)
	packet(12348, false)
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
func gatewayLinks(t *testing.T, c *pb.L3bServiceClient, parent *pb.ObjectRefT) *pb.ServiceListT {
	t.Helper()
	r, err := pb.Call(t.Context(), c.ListVirtualServices, &pb.ListVirtualServicesRequestT{Parent: parent})
	require.NoError(t, err)
	require.True(t, r.Page.Complete)
	return &pb.ServiceListT{Members: []*pb.ServiceBindingT{{Service: parent, MembershipRevision: r.Page.MembershipRevision}}}
}

// gatewayBatch pairs deadlines and weights with every real in listing order.
//
// Each update uses the current assignment and CAS token across all pages.
// A zero deadline disables the real regardless of its weight.
func gatewayBatch(t *testing.T, c *pb.L3bServiceClient, ref *pb.ObjectRefT, deadlines []uint64, weights ...uint32) *pb.BatchUpdateRealServerStateRequestT {
	t.Helper()
	states, err := pb.Call(t.Context(), c.ListRealServerStates, &pb.ListRealServerStatesRequestT{Vs: ref})
	require.NoError(t, err)
	for !states.End.Complete {
		require.NotEmpty(t, states.End.NextCursor)
		page, err := pb.Call(t.Context(), c.ListRealServerStates, &pb.ListRealServerStatesRequestT{Vs: ref, Cursor: states.End.NextCursor})
		require.NoError(t, err)
		states.States = append(states.States, page.States...)
		states.End = page.End
	}
	require.Len(t, states.States, len(weights))
	require.Len(t, deadlines, len(states.States))
	group := &pb.BatchUpdateRealServerStateGroupT{Vs: ref}
	for idx, row := range states.States {
		group.Targets = append(group.Targets, &pb.SetOperationalStateT{Real: row.Real, AssignmentId: row.AssignmentId, ExpectedToken: row.Token, Sequence: row.Sequence + 1, Enabled: new(deadlines[idx] != 0), Weight: &weights[idx], ValidUntilMs: &deadlines[idx]})
	}
	return &pb.BatchUpdateRealServerStateRequestT{Groups: []*pb.BatchUpdateRealServerStateGroupT{group}}
}

// applyBatch checks each receipt in one group for rejections despite RPC success.
func applyBatch(t *testing.T, c *pb.L3bServiceClient, batch *pb.BatchUpdateRealServerStateRequestT) {
	t.Helper()
	result, err := pb.Call(t.Context(), c.BatchUpdateRealServerState, batch)
	require.NoError(t, err)
	require.Len(t, result.Results, 1)
	require.Nil(t, result.Results[0].Error)
	require.Len(t, result.Results[0].Targets, len(batch.Groups[0].Targets))
	for _, target := range result.Results[0].Targets {
		require.NotEmpty(t, target.Token)
	}
}
