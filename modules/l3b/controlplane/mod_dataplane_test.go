package l3b_test

import (
	"context"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
)

// Test_L3BModule_NativeRPCAndDataplane runs the production factory in another
// mapping and sends packets through its v1-published native configurations.
func Test_L3BModule_NativeRPCAndDataplane(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: uint64(128 * datasize.MB), Devices: []string{"port0"}, DeviceTypes: []string{"plain"},
		Modules: []string{"l3b", "forward"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	originalInstance := dataplane.Instance()
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(cpconfig.WithDelivery(dataplane.Deliver)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, module.Close()) })
	require.NotSame(t, originalInstance.Dp, module.NativeAgent().Instance.Dp)
	require.NoError(t, dataplane.UseAllocatorMapping(module.NativeAgent().Instance))

	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.WaitForHandlers(true))
	module.RegisterService(server)
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close(); <-served })
	connection, err := grpc.NewClient("passthrough:///l3b", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := l3bpb.NewL3BServiceClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	requests := []*l3bpb.VirtualService{}
	for _, family := range []string{"4", "6"} {
		request := serviceWithRealServer("svc" + family)
		request.SessionIndexSize = 64
		request.SourceFilterRules = []*l3bpb.SourceFilterRule{{
			Net4S:      []*commonpb.IPv4Network{commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("0.0.0.0/0"))},
			Net6S:      []*commonpb.IPv6Network{commonpb.NewIPv6NetworkFrom6(xnetip.MustParseNetwork6("::/0"))},
			PortRanges: []*filterpb.PortRange{{From: 80, To: 80}},
		}}
		if family == "6" {
			request.RealServers[0].DestinationAddress = net.ParseIP("2001:db8:2::1").To16()
			request.RealServers[0].SourceNetwork = commonpb.NewIPNetworkFrom(xnetip.MustParseNetwork("2001:db8:3::/64"))
		}
		_, err := client.CreateService(ctx, &l3bpb.CreateServiceRequest{Service: request})
		require.NoError(t, err)
		_, err = client.UpdateRealServerState(ctx, &l3bpb.UpdateRealServerStateRequest{Service: request.Name, RealServerIndex: 0, Enabled: true})
		require.NoError(t, err)
		requests = append(requests, request)
	}
	_, err = client.UpdateModuleConfig(ctx, &l3bpb.UpdateModuleConfigRequest{Config: &l3bpb.ModuleConfig{Name: "test", DestinationFilterRules: []*l3bpb.DestinationFilterRule{
		{Service: "svc6", ProtoRanges: []*filterpb.ProtoRange{{From: 17 << 8, To: 17<<8 | 255}}},
		{Service: "svc4", Net4S: []*commonpb.IPv4Network{commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("0.0.0.0/0"))}, ProtoRanges: []*filterpb.ProtoRange{{From: 17 << 8, To: 17<<8 | 255}}},
		{Service: "svc6", Net6S: []*commonpb.IPv6Network{commonpb.NewIPv6NetworkFrom6(xnetip.MustParseNetwork6("::/0"))}, ProtoRanges: []*filterpb.ProtoRange{{From: 17 << 8, To: 17<<8 | 255}}},
	}}})
	require.NoError(t, err)
	owner, err := agent.Attach(dataplane.Instance(), "topology", uint64(16*datasize.MB))
	require.NoError(t, err)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{
		{Target: "port0", Mode: forwardshm.ModeOut, Src4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}},
		{Target: "port0", Mode: forwardshm.ModeOut, Src6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}, Dst6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{sink}, options...))
	require.NoError(t, cpconfig.UpdateFunctions(owner.Instance, []cpconfig.FunctionConfig{{Name: "test", Chains: []cpconfig.FunctionChainConfig{{Chain: cpconfig.ChainConfig{Name: "test", Modules: []cpconfig.ChainModuleConfig{{Type: "l3b", Name: "test"}, {Type: "forward", Name: "sink"}}}, Weight: 1}}}}, options...))
	require.NoError(t, cpconfig.UpdatePipelines(owner.Instance, []cpconfig.PipelineConfig{{Name: "test", Functions: []string{"test"}}, {Name: "out"}}, options...))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "test", Weight: 1}}, Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{device}, options...))
	for index, request := range requests {
		ethernet := &layers.Ethernet{SrcMAC: net.HardwareAddr{0, 1, 2, 3, 4, 5}, DstMAC: net.HardwareAddr{6, 7, 8, 9, 10, 11}, EthernetType: layers.EthernetTypeIPv4}
		udp := &layers.UDP{SrcPort: 12345, DstPort: 80}
		var network gopacket.SerializableLayer
		if index == 0 {
			ipv4 := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP("10.0.0.1"), DstIP: net.ParseIP("192.0.2.100")}
			require.NoError(t, udp.SetNetworkLayerForChecksum(ipv4))
			network = ipv4
		} else {
			ethernet.EthernetType = layers.EthernetTypeIPv6
			ipv6 := &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolUDP, SrcIP: net.ParseIP("2001:db8::1"), DstIP: net.ParseIP("2001:db8:ffff::1")}
			require.NoError(t, udp.SetNetworkLayerForChecksum(ipv6))
			network = ipv6
		}
		buffer := gopacket.NewSerializeBuffer()
		require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, ethernet, network, udp, gopacket.Payload("native l3b")))
		result, err := dataplane.Round(0, 0, buffer.Bytes())
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		packet := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
		require.Equal(t, net.IP(request.RealServers[0].DestinationAddress).String(), packet.NetworkLayer().NetworkFlow().Dst().String())
		page, err := client.ListSessions(ctx, &l3bpb.ListSessionsRequest{Service: request.Name, Limit: 1})
		require.NoError(t, err)
		require.Len(t, page.Sessions, 1)
		require.EqualValues(t, 12345, page.Sessions[0].SourcePort)
		require.Equal(t, request.RealServers[0].DestinationAddress, page.Sessions[0].RealAddress)
		require.Greater(t, page.Sessions[0].ExpiresAt, page.NowNs)
		counts := nativeServiceCounts(t, owner.Instance, request.Name)
		require.EqualValues(t, 1, counts["incoming"])
		require.EqualValues(t, 1, counts["real/0"])
		replacement := proto.Clone(request).(*l3bpb.VirtualService)
		replacement.HashMask = 7
		_, err = client.UpdateService(ctx, &l3bpb.UpdateServiceRequest{Service: replacement})
		require.NoError(t, err)
		after, err := client.ListSessions(ctx, &l3bpb.ListSessionsRequest{Service: request.Name, Limit: 10})
		require.NoError(t, err)
		require.Equal(t, page.Sessions, after.Sessions)
		require.Equal(t, counts, nativeServiceCounts(t, owner.Instance, request.Name))
		_, err = client.DeleteService(ctx, &l3bpb.DeleteServiceRequest{Name: request.Name})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	}
}

func nativeServiceCounts(t *testing.T, instance *zone.Instance, name string) map[string]uint64 {
	t.Helper()
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	groups, err := generation.Counters([]zone.CounterTag{{Key: "object_name", Value: name}, {Key: "kind", Value: "object"}})
	require.NoError(t, err)
	counts := map[string]uint64{}
	for _, group := range groups {
		for _, counter := range group.Counters {
			for _, values := range counter.Values {
				counts[counter.Name] += values[0]
			}
		}
	}
	return counts
}
