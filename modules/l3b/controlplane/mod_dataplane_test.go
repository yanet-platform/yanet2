package l3b_test

import (
	"cmp"
	"context"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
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

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v1"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// nativeDataplane starts a helper with one input device that loads the L3B
// and forward modules and both L3B object types.
func nativeDataplane(t *testing.T) *nativetest.Dataplane {
	t.Helper()
	return nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: uint64(128 * datasize.MB), Devices: []string{"port0"}, DeviceTypes: []string{"plain"},
		Modules: []string{"l3b", "forward"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
}

// nativePipeline publishes, through an agent of its own, the chain the "test"
// module configuration is reached through: L3B, then a forward sink to the
// "port0" device. The module configuration is published first.
func nativePipeline(t *testing.T, dataplane *nativetest.Dataplane) {
	t.Helper()
	owner, err := agent.Attach(dataplane.Instance(), "topology", uint64(16*datasize.MB))
	require.NoError(t, err)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Mode: forwardshm.ModeOut, Src4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}},
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Mode: forwardshm.ModeOut, Src6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}, Dst6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{sink}, options...))
	require.NoError(t, cpconfig.UpdateFunctions(owner.Instance, []cpconfig.FunctionConfig{{Name: "test", Chains: []cpconfig.FunctionChainConfig{{Chain: cpconfig.ChainConfig{Name: "test", Modules: []cpconfig.ChainModuleConfig{{Type: "l3b", Name: "test"}, {Type: "forward", Name: "sink"}}}, Weight: 1}}}}, options...))
	require.NoError(t, cpconfig.UpdatePipelines(owner.Instance, []cpconfig.PipelineConfig{{Name: "test", Functions: []string{"test"}}, {Name: "out"}}, options...))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "test", Weight: 1}}, Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{device}, options...))
}

// Test_L3BModule_NativeRPCAndDataplane verifies that the production module
// built in another mapping serves the v1 RPCs: for each address family an
// admitted frame is forwarded to its real server, listed as a session and
// counted, and a frame outside the source filter or every destination rule
// is dropped and leaves no session.
func Test_L3BModule_NativeRPCAndDataplane(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplane(t)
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
	client := l3bfb.NewL3bServiceClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	requests := []*l3bfb.VirtualServiceT{}
	for _, family := range []string{"4", "6"} {
		request := serviceWithRealServer("svc" + family)
		request.SessionIndexSize = 64
		request.SourceFilterRules = []*l3bfb.SourceFilterRuleT{{
			Net4s:      []*commonfb.IPv4NetworkT{commonfb.NewIPv4Network(xnetip.MustParseNetwork4("10.0.0.0/24"))},
			Net6s:      []*commonfb.IPv6NetworkT{commonfb.NewIPv6Network(xnetip.MustParseNetwork6("2001:db8::/64"))},
			PortRanges: []*filterfb.PortRangeT{{From: 80, To: 80}},
		}}
		if family == "6" {
			request.RealServers[0].DestinationAddress = net.ParseIP("2001:db8:2::1").To16()
			request.RealServers[0].SourceNetwork = commonfb.NewIPNetwork(xnetip.MustParseNetwork("2001:db8:3::/64"))
		} else {
			request.SessionTimeouts = &l3bfb.SessionTimeoutsT{Udp: 500}
		}
		_, err := client.CreateService(ctx, l3bfb.NewCreateServiceRequest(request))
		require.NoError(t, err)
		_, err = client.UpdateRealServerState(ctx, l3bfb.NewUpdateRealServerStateRequest(request.Name, 0, true))
		require.NoError(t, err)
		requests = append(requests, request)
	}
	udp := []*filterfb.ProtoRangeT{{From: 17 << 8, To: 17<<8 | 255}}
	rules := []*l3bfb.DestinationFilterRuleT{
		{Service: "svc6", ProtoRanges: udp},
		{Service: "svc4", Net4s: []*commonfb.IPv4NetworkT{commonfb.NewIPv4Network(xnetip.MustParseNetwork4("192.0.2.0/24"))}, ProtoRanges: udp},
		{Service: "svc6", Net6s: []*commonfb.IPv6NetworkT{commonfb.NewIPv6Network(xnetip.MustParseNetwork6("2001:db8:ffff::/64"))}, ProtoRanges: udp},
	}
	_, err = client.UpdateModuleConfig(ctx, l3bfb.NewUpdateModuleConfigRequest(&l3bfb.ModuleConfigT{Name: "test", DestinationFilterRules: rules}))
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	// The helper's clock stands still: a deadline is a fixed lifetime ahead.
	require.NoError(t, dataplane.SetTime(time.Unix(1000, 0)))
	for index, request := range requests {
		// Each family names its admitted client and service address, and one
		// address outside the source filter and outside every destination rule.
		ipv6 := index != 0
		source, destination := "10.0.0.1", "192.0.2.100"
		outsideSource, outsideDestination := "10.1.0.1", "198.51.100.200"
		if ipv6 {
			source, destination = "2001:db8::1", "2001:db8:ffff::1"
			outsideSource, outsideDestination = "2001:db9::1", "2001:db8:1::1"
		}
		udpLifetime := 60 * time.Second
		if !ipv6 {
			udpLifetime = 500 * time.Millisecond
		}
		instance := dataplane.Instance()
		admitted := nativeFrame(t, ipv6, layers.IPProtocolUDP, source, destination, 12345, 80)
		result, err := dataplane.Round(0, 0, admitted)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		packet := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
		require.Equal(t, net.IP(request.RealServers[0].DestinationAddress).String(), packet.NetworkLayer().NetworkFlow().Dst().String())
		pageResponse, err := client.ListSessions(ctx, l3bfb.NewListSessionsRequest(request.Name, 0, 1))
		require.NoError(t, err)
		page := pageResponse.UnPack()
		require.Len(t, page.Sessions, 1)
		require.EqualValues(t, 12345, page.Sessions[0].SourcePort)
		require.Equal(t, request.RealServers[0].DestinationAddress, page.Sessions[0].RealAddress)
		require.Equal(t, page.NowNs+uint64(udpLifetime), page.Sessions[0].ExpiresAt)
		counts := nativeServiceCounts(t, instance, request.Name)
		require.EqualValues(t, 1, counts["incoming"])
		require.EqualValues(t, 1, counts["real/0"])
		// A session is keyed by source address and port, and every refused
		// frame comes from another source port than the admitted session, so
		// no session answers it before the refusal is reached.
		for _, tc := range []struct {
			name                string
			protocol            layers.IPProtocol
			source, destination string
			port                uint16
			moved               []string
		}{
			{"service port outside the source filter", layers.IPProtocolUDP, source, destination, 81, []string{"filter_rejected", "incoming"}},
			{"source address outside the source filter", layers.IPProtocolUDP, outsideSource, destination, 80, []string{"filter_rejected", "incoming"}},
			{"protocol outside every destination rule", layers.IPProtocolTCP, source, destination, 80, nil},
			{"destination outside every destination rule", layers.IPProtocolUDP, source, outsideDestination, 80, nil},
		} {
			result, err := dataplane.Round(0, 0, nativeFrame(t, ipv6, tc.protocol, tc.source, tc.destination, 23456, tc.port))
			require.NoError(t, err)
			require.Empty(t, result.Output, tc.name)
			require.Len(t, result.Drop, 1, tc.name)
			moved := nativeServiceCounts(t, instance, request.Name)
			require.Equal(t, tc.moved, movedCounters(counts, moved), tc.name)
			counts = moved
		}
		unchangedResponse, err := client.ListSessions(ctx, l3bfb.NewListSessionsRequest(request.Name, 0, 10))
		require.NoError(t, err)
		unchanged := unchangedResponse.UnPack()
		require.Equal(t, page.Sessions, unchanged.Sessions, "a refused flow leaves no session")

		// A TCP flow of the admitted client is pinned like the UDP one.
		tcpRule := &l3bfb.DestinationFilterRuleT{Service: request.Name, ProtoRanges: []*filterfb.ProtoRangeT{{From: 6 << 8, To: 6<<8 | 255}}}
		if ipv6 {
			tcpRule.Net6s = []*commonfb.IPv6NetworkT{commonfb.NewIPv6Network(xnetip.MustParseNetwork6("2001:db8:ffff::/64"))}
		} else {
			tcpRule.Net4s = []*commonfb.IPv4NetworkT{commonfb.NewIPv4Network(xnetip.MustParseNetwork4("192.0.2.0/24"))}
		}
		_, err = client.UpdateModuleConfig(ctx, l3bfb.NewUpdateModuleConfigRequest(&l3bfb.ModuleConfigT{Name: "test", DestinationFilterRules: append(slices.Clone(rules), tcpRule)}))
		require.NoError(t, err)
		syn := nativeFrame(t, ipv6, layers.IPProtocolTCP, source, destination, 54321, 80)
		result, err = dataplane.Round(0, 0, syn)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)

		// The helper maps the file a second time. The real's counter
		// resolves in that mapping, and both flows keep passing and
		// counting through their pins once the ring no longer offers the
		// real.
		_, err = client.UpdateRealServerWeight(ctx, l3bfb.NewUpdateRealServerWeightRequest(request.Name, 0, 0))
		require.NoError(t, err)
		sent := map[string][2]uint64{}
		for _, name := range []string{"incoming", "real/0"} {
			sent[name] = nativeServiceAmounts(t, instance, request.Name, name)
		}
		counts = nativeServiceCounts(t, instance, request.Name)
		for _, frame := range [][]byte{admitted, syn} {
			result, err = dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
		}
		moved := nativeServiceCounts(t, instance, request.Name)
		require.Equal(t, []string{"incoming", "real/0"}, movedCounters(counts, moved))
		counts = moved
		for _, name := range []string{"incoming", "real/0"} {
			amounts := nativeServiceAmounts(t, instance, request.Name, name)
			require.Equal(t, [2]uint64{2, uint64(len(admitted) + len(syn))},
				[2]uint64{amounts[0] - sent[name][0], amounts[1] - sent[name][1]}, name)
		}

		// Page through both pins and check their deadlines against the clock.
		firstResponse, err := client.ListSessions(ctx, l3bfb.NewListSessionsRequest(request.Name, 0, 1))
		require.NoError(t, err)
		first := firstResponse.UnPack()
		require.Len(t, first.Sessions, 1)
		require.NotZero(t, first.NextCursor)
		secondResponse, err := client.ListSessions(ctx, l3bfb.NewListSessionsRequest(request.Name, first.NextCursor, 1))
		require.NoError(t, err)
		second := secondResponse.UnPack()
		require.Len(t, second.Sessions, 1)
		// A full page ends with a cursor; an empty page ends the listing.
		lastResponse, err := client.ListSessions(ctx, l3bfb.NewListSessionsRequest(request.Name, second.NextCursor, 1))
		require.NoError(t, err)
		last := lastResponse.UnPack()
		require.Empty(t, last.Sessions)
		require.Zero(t, last.NextCursor)
		pinned := byPort(first.Sessions, second.Sessions)
		require.Equal(t, []uint32{12345, 54321}, []uint32{pinned[0].SourcePort, pinned[1].SourcePort})
		require.Equal(t, first.NowNs+uint64(udpLifetime), pinned[0].ExpiresAt)
		require.Equal(t, first.NowNs+uint64(60*time.Second), pinned[1].ExpiresAt)

		// The replacement keeps the table: the pins, their counters and the
		// pinned traffic survive it.
		replacement := *request
		replacement.HashMask = 7
		_, err = client.UpdateService(ctx, l3bfb.NewUpdateServiceRequest(&replacement))
		require.NoError(t, err)
		keptResponse, err := client.ListSessions(ctx, l3bfb.NewListSessionsRequest(request.Name, 0, 10))
		require.NoError(t, err)
		kept := keptResponse.UnPack()
		require.Equal(t, pinned, byPort(kept.Sessions))
		require.Equal(t, counts, nativeServiceCounts(t, instance, request.Name))
		result, err = dataplane.Round(0, 0, admitted)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)

		if !ipv6 {
			deadline := time.Unix(0, int64(pinned[0].ExpiresAt))
			require.NoError(t, dataplane.SetTime(deadline.Add(-time.Nanosecond)))
			beforeDeadlineResponse, err := client.ListSessions(ctx, l3bfb.NewListSessionsRequest(request.Name, 0, 10))
			require.NoError(t, err)
			beforeDeadline := beforeDeadlineResponse.UnPack()
			require.Equal(t, pinned, byPort(beforeDeadline.Sessions))
			require.NoError(t, dataplane.SetTime(deadline))
			atDeadlineResponse, err := client.ListSessions(ctx, l3bfb.NewListSessionsRequest(request.Name, 0, 10))
			require.NoError(t, err)
			atDeadline := atDeadlineResponse.UnPack()
			require.Equal(t, pinned[1:], atDeadline.Sessions)
		}

		// Past its deadline a session leaves the listing.
		require.NoError(t, dataplane.SetTime(time.Unix(0, int64(first.NowNs)).Add(61*time.Second)))
		expiredResponse, err := client.ListSessions(ctx, l3bfb.NewListSessionsRequest(request.Name, 0, 10))
		require.NoError(t, err)
		expired := expiredResponse.UnPack()
		require.Empty(t, expired.Sessions)
		_, err = client.DeleteService(ctx, l3bfb.NewDeleteServiceRequest(request.Name))
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	}
}

// byPort returns the session records sorted by source port.
func byPort(pages ...[]*l3bfb.SessionRecordT) []*l3bfb.SessionRecordT {
	var records []*l3bfb.SessionRecordT
	for _, page := range pages {
		records = append(records, page...)
	}
	slices.SortFunc(records, func(a, b *l3bfb.SessionRecordT) int { return cmp.Compare(a.SourcePort, b.SourcePort) })
	return records
}

// Test_L3BModule_RestartKeepsPinnedTrafficUntilReplacement verifies that the
// configuration a predecessor published keeps serving its pinned flows once
// its successor attaches, that the successor's service starts over a table of
// its own, and that the predecessor's memory is reclaimed only once no
// configuration of it is published any more.
func Test_L3BModule_RestartKeepsPinnedTrafficUntilReplacement(t *testing.T) {
	dataplane := nativeDataplane(t)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	config := objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}}},
		RealServers:       []objectshm.RealServer{{Type: objectshm.IPv4, DestinationAddress: netip.MustParseAddr("192.0.2.1"), SourceNet: xnetip.MustParseNetwork("198.51.100.0/24")}},
		RingCapacity:      1,
	}
	rules := []moduleshm.DestinationFilterRule{{
		VirtualService: "svc",
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		ProtoRanges:    filter.ProtoRanges{{From: 17 << 8, To: 17<<8 | 255}},
	}}
	// publish builds the service over a table of the owner's own.
	publish := func(owner *agent.Agent) *objectshm.VirtualService {
		table, err := objectshm.NewSessionTable(owner, "svc", 1, 64, 0)
		require.NoError(t, err)
		service, err := objectshm.NewVirtualService(owner, "svc", config, table)
		require.NoError(t, err)
		require.NoError(t, cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{service.Object(), table.Object()}, options...))
		return service
	}
	// superseded counts the attachments of the module's agent name that
	// still hold memory behind the latest one.
	superseded := func() int {
		for _, entry := range dataplane.Instance().Agents() {
			if entry.Name == "l3b" {
				return entry.Superseded
			}
		}
		return -1
	}

	predecessor, err := agent.Attach(dataplane.Instance(), "l3b", uint64(16*datasize.MB))
	require.NoError(t, err)
	service := publish(predecessor)
	require.NoError(t, service.SetRealServerState(0, true))
	require.NoError(t, service.UpdateRing([]uint32{0}))
	module, err := moduleshm.NewConfig(predecessor, "test", rules)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(predecessor.Instance, []*layout.CpModule{module}, options...))
	nativePipeline(t, dataplane)
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.100", 12345, 80)
	forwarded := func(dropped bool) {
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		if dropped {
			require.Len(t, result.Drop, 1)
			return
		}
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
	}
	forwarded(false)
	// The flow is pinned: it passes once the ring no longer offers the real.
	require.NoError(t, service.UpdateRing(nil))
	forwarded(false)

	successor, err := agent.Attach(dataplane.Instance(), "l3b", uint64(16*datasize.MB))
	require.NoError(t, err)
	require.Equal(t, 1, superseded())
	// The predecessor's configuration is still the published one.
	forwarded(false)

	replacement := publish(successor)
	sessions, next, _, err := replacement.ReadSessions(successor.Instance, 0, 100)
	require.NoError(t, err)
	require.Empty(t, sessions)
	require.Zero(t, next)
	forwarded(true)
	require.NoError(t, replacement.SetRealServerState(0, true))
	require.NoError(t, replacement.UpdateRing([]uint32{0}))
	forwarded(false)
	sessions, next, _, err = replacement.ReadSessions(successor.Instance, 0, 100)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	require.Zero(t, next)

	// The predecessor's module configuration is published until the
	// successor's replaces it; only then is the predecessor reclaimed.
	require.Equal(t, 1, superseded())
	module, err = moduleshm.NewConfig(successor, "test", rules)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(successor.Instance, []*layout.CpModule{module}, options...))
	require.Equal(t, 0, superseded())
	forwarded(false)
}

// nativeServiceAmounts returns the packets and the bytes of one counter of a
// service, summed over the workers.
func nativeServiceAmounts(t *testing.T, instance *zone.Instance, name, counter string) [2]uint64 {
	t.Helper()
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	groups, err := generation.Counters([]zone.CounterTag{{Key: "object_name", Value: name}, {Key: "kind", Value: "object"}})
	require.NoError(t, err)
	var amounts [2]uint64
	for _, group := range groups {
		for _, entry := range group.Counters {
			if entry.Name != counter {
				continue
			}
			for _, values := range entry.Values {
				amounts[0] += values[0]
				amounts[1] += values[1]
			}
		}
	}
	return amounts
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

// nativeFrame builds one client frame of the address family that carries a
// UDP or a TCP header and a small payload.
func nativeFrame(t *testing.T, ipv6 bool, protocol layers.IPProtocol, source, destination string, sourcePort, destinationPort uint16) []byte {
	t.Helper()
	ethernet := &layers.Ethernet{SrcMAC: net.HardwareAddr{0, 1, 2, 3, 4, 5}, DstMAC: net.HardwareAddr{6, 7, 8, 9, 10, 11}, EthernetType: layers.EthernetTypeIPv4}
	var network gopacket.SerializableLayer
	if ipv6 {
		ethernet.EthernetType = layers.EthernetTypeIPv6
		network = &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: protocol, SrcIP: net.ParseIP(source), DstIP: net.ParseIP(destination)}
	} else {
		network = &layers.IPv4{Version: 4, TTL: 64, Protocol: protocol, SrcIP: net.ParseIP(source), DstIP: net.ParseIP(destination)}
	}
	var transport gopacket.SerializableLayer
	switch protocol {
	case layers.IPProtocolTCP:
		tcp := &layers.TCP{SrcPort: layers.TCPPort(sourcePort), DstPort: layers.TCPPort(destinationPort), Seq: 1, Window: 1024}
		require.NoError(t, tcp.SetNetworkLayerForChecksum(network.(gopacket.NetworkLayer)))
		transport = tcp
	default:
		udp := &layers.UDP{SrcPort: layers.UDPPort(sourcePort), DstPort: layers.UDPPort(destinationPort)}
		require.NoError(t, udp.SetNetworkLayerForChecksum(network.(gopacket.NetworkLayer)))
		transport = udp
	}
	buffer := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, ethernet, network, transport, gopacket.Payload("native l3b")))
	return buffer.Bytes()
}

// movedCounters returns, sorted, the counters whose values differ between two reads.
func movedCounters(before, after map[string]uint64) []string {
	var moved []string
	for name, value := range after {
		if value != before[name] {
			moved = append(moved, name)
		}
	}
	slices.Sort(moved)
	return moved
}
