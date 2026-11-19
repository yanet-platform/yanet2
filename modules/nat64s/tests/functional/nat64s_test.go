package nat64s_test

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/nat64s/controlplane"
	nat64spb "github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64spb/v1"
	fwstatemap "github.com/yanet-platform/yanet2/objects/fwstate/controlplane"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
)

// The endpoints of the scenarios: the client, the public addresses its
// flows are translated to, and the remote, as IPv4 and as embedded under
// the NAT64 prefix. The public addresses are also given in the wire form,
// big-endian integers.
const (
	clientAddress        = "2001:db8::1"
	poolAddress          = "198.51.100.1"
	poolAddressWire      = 0xc6336401
	otherPoolAddress     = "198.51.100.2"
	otherPoolAddressWire = 0xc6336402
	remoteAddress4       = "192.0.2.34"
	remoteAddress6       = "2001:db8:64::c000:222"
	// The scenarios' prefix: the Well-Known Prefix stands for global
	// IPv4 addresses only (RFC 6052 3.1), these remotes for documentation.
	nat64Prefix = "2001:db8:64::/96"
)

var (
	clientHardware  = xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01"))
	gatewayHardware = xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55"))
)

// mustIPv6Prefix builds the wire prefix of valid text, panicking on a
// programming error in the test data.
func mustIPv6Prefix(value string) *commonpb.IPv6Prefix {
	prefix, err := commonpb.NewIPv6PrefixFromPrefix(netip.MustParsePrefix(value))
	if err != nil {
		panic(err)
	}
	return prefix
}

// sessionConfig is a whole config under the scenarios' prefix, translated
// to the public address of the scenarios.
func sessionConfig(mapName string) *nat64spb.Config {
	return sessionConfigFromPool(mapName, poolAddressWire)
}

// sessionConfigFromPool is sessionConfig, translated to the given public
// address in its wire form.
func sessionConfigFromPool(mapName string, pool uint32) *nat64spb.Config {
	return &nat64spb.Config{
		Prefixes: []*commonpb.IPv6Prefix{mustIPv6Prefix(nat64Prefix)},
		Pool:     []*commonpb.IPv4Address{{Addr: pool}},
		Map:      mapName,
	}
}

// sessionMapType is the type the session maps are registered under: the
// fwstate map service's nat64 kind.
const sessionMapType = "nat64state_map"

// setupNAT64sHarness wires the module end to end, down to its service over
// the real backend, next to the map service its session maps come from.
//
// The maps are standalone objects the fwstate map service creates and the
// configs link by name; the scenarios create them as a deployment does.
// The maps are created small: the default sizing needs a block as large
// as the allocator's largest, which a sanitizer build cannot provide.
func setupNAT64sHarness(
	t *testing.T,
) (*dataplaneut.Harness, *ffi.Agent, *fwstatemap.FWStateMapService, *nat64s.NAT64sService) {
	t.Helper()

	return setupNAT64sHarnessInZone(t, 16*datasize.MB)
}

// setupNAT64sHarnessInZone is setupNAT64sHarness in an agent zone of the
// given size.
func setupNAT64sHarnessInZone(
	t *testing.T,
	zone datasize.ByteSize,
) (*dataplaneut.Harness, *ffi.Agent, *fwstatemap.FWStateMapService, *nat64s.NAT64sService) {
	t.Helper()

	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(64 * datasize.MB),
		DPMemory:      uint64(4 * datasize.MB),
		WorkerCount:   1,
		Devices:       []string{"port0"},
		Modules:       []string{"nat64s", "forward"},
		DevicesToLoad: []string{"plain"},
		ObjectsToLoad: []string{sessionMapType},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	agent, err := harness.SharedMemory().AgentAttach(
		"nat64s-functional-test",
		0,
		zone,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	// Both services share the agent here; a deployment gives each its own.
	// The map service is the native control plane's: it takes the native
	// view of the agent the cgo module attached, and hands its
	// publications to the harness's workers.
	maps := fwstatemap.NewFWStateMapService(
		harness.NativeAgent(t, agent),
		fwstatemap.WithUpdateOptions(cpconfig.WithDelivery(harness.NativeDelivery(t))),
	)
	registry := nat64s.NewMapRegistry(agent)
	service := nat64s.NewNAT64sService(nat64s.NewBackend(agent, registry))

	return harness, agent, maps, service
}

// createSessionMap creates a small session map through the map service.
func createSessionMap(t *testing.T, maps *fwstatemap.FWStateMapService, name string) {
	t.Helper()

	_, err := maps.CreateMap(t.Context(), &fwstatemappb.CreateMapRequest{
		Name:             name,
		Kind:             fwstatemappb.Kind_NAT64,
		IndexSize:        1024,
		ExtraBucketCount: 64,
	})
	require.NoError(t, err)
}

// sessionMapStats returns the statistics of the named session map's lan
// and wan tables.
func sessionMapStats(
	t *testing.T,
	maps *fwstatemap.FWStateMapService,
) (*fwstatemappb.MapStats, *fwstatemappb.MapStats) {
	t.Helper()

	resp, err := maps.GetMapStats(
		t.Context(),
		&fwstatemappb.GetMapStatsRequest{Name: "sessions"},
	)
	require.NoError(t, err)
	return resp.GetStats(), resp.GetWanStats()
}

// wireNAT64sPipeline routes a device's traffic through the nat64s config
// and out of the device again.
func wireNAT64sPipeline(
	t *testing.T,
	harness *dataplaneut.Harness,
	agent *ffi.Agent,
	configName string,
) {
	t.Helper()

	sinkName := configName + "-sink"
	sinkRules := []forwardshm.ForwardRule{
		{
			Target:  "port0",
			Mode:    forwardshm.ModeOut,
			Counter: "sink4",
			Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		},
		{
			Target:  "port0",
			Mode:    forwardshm.ModeOut,
			Counter: "sink6",
			Src6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		},
		{
			Target:  "port0",
			Mode:    forwardshm.ModeOut,
			Counter: "sink_l2",
			Devices: filter.Devices{{Name: "port0"}},
		},
	}
	// The forward control plane builds its configs natively: through the
	// harness's view of the agent, handing the workers their contexts as
	// the harness needs.
	sinkHandle, err := forward.NewBackend(
		harness.NativeAgent(t, agent),
		cpconfig.WithDelivery(harness.NativeDelivery(t)),
	).Update(sinkName, forward.RuleSet{Compiled: sinkRules})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sinkHandle.Free() })

	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: configName,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name: configName + "_chain",
				Modules: []ffi.ChainModuleConfig{
					{Type: "nat64s", Name: configName},
					{Type: "forward", Name: sinkName},
				},
			},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{
		Name:      configName,
		Functions: []string{configName},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "dummy"}))
	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
}

// tcpSegment carries the TCP fields the scenarios vary.
type tcpSegment struct {
	SrcPort layers.TCPPort
	DstPort layers.TCPPort
	SYN     bool
	ACK     bool
}

// frame6 builds an Ethernet frame from the client carrying an IPv6 packet
// with the TCP segment, its checksum computed over that IPv6 header.
func frame6(t *testing.T, src, dst string, segment tcpSegment) gopacket.Packet {
	t.Helper()

	ip := &layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolTCP,
		SrcIP:      net.ParseIP(src),
		DstIP:      net.ParseIP(dst),
	}
	tcp := tcpSegmentLayer(segment)
	tcp.SetNetworkLayerForChecksum(ip)

	return xpacket.LayersToPacket(
		t,
		&layers.Ethernet{
			SrcMAC:       clientHardware,
			DstMAC:       gatewayHardware,
			EthernetType: layers.EthernetTypeIPv6,
		},
		ip,
		tcp,
	)
}

// frame4 builds an Ethernet frame from the gateway carrying an IPv4 packet
// with the TCP segment, its checksum computed over that IPv4 header.
func frame4(t *testing.T, src, dst string, segment tcpSegment) gopacket.Packet {
	t.Helper()

	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP(src),
		DstIP:    net.ParseIP(dst),
	}
	tcp := tcpSegmentLayer(segment)
	tcp.SetNetworkLayerForChecksum(ip)

	return xpacket.LayersToPacket(
		t,
		&layers.Ethernet{
			SrcMAC:       gatewayHardware,
			DstMAC:       clientHardware,
			EthernetType: layers.EthernetTypeIPv4,
		},
		ip,
		tcp,
	)
}

// tcpSegmentLayer builds the segment's header.
func tcpSegmentLayer(segment tcpSegment) *layers.TCP {
	return &layers.TCP{
		SrcPort: segment.SrcPort,
		DstPort: segment.DstPort,
		SYN:     segment.SYN,
		ACK:     segment.ACK,
		Window:  0xffff,
	}
}

// soleOutput asserts the round emitted exactly one packet and returns it
// parsed.
func soleOutput(t *testing.T, result *dataplaneut.Result) gopacket.Packet {
	t.Helper()

	require.Len(t, result.Output, 1)
	require.Empty(t, result.Drop)

	return xpacket.ParseEtherPacket(result.Output[0].RawData)
}

// Test_NAT64sService_UpdateConfig_PublishesTranslatingConfig verifies that
// a config published through the service translates a client's packet from
// its public address and routes the remote's reply back to the client: the
// session tables the config names are linked, and the public address
// reaches the dataplane as the address that was sent.
func Test_NAT64sService_UpdateConfig_PublishesTranslatingConfig(t *testing.T) {
	harness, agent, maps, service := setupNAT64sHarness(t)
	createSessionMap(t, maps, "sessions")

	_, err := service.UpdateConfig(t.Context(), &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: sessionConfig("sessions"),
	})
	require.NoError(t, err)
	wireNAT64sPipeline(t, harness, agent, "t0")

	// The client's port lies below the default window, so the session's
	// port is a translated one.
	result, err := harness.HandlePackets(frame6(
		t,
		clientAddress,
		remoteAddress6,
		tcpSegment{SrcPort: 80, DstPort: 443, SYN: true},
	))
	require.NoError(t, err)
	translated := soleOutput(t, result)
	ipv4, ok := translated.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
	require.True(t, ok, "the client's packet must leave as IPv4")
	require.Equal(t, poolAddress, ipv4.SrcIP.String())
	require.Equal(t, remoteAddress4, ipv4.DstIP.String())
	outbound, ok := translated.Layer(layers.LayerTypeTCP).(*layers.TCP)
	require.True(t, ok, "the client's packet must keep its TCP segment")
	require.Equal(t, layers.TCPPort(443), outbound.DstPort)
	require.GreaterOrEqual(t, uint16(outbound.SrcPort), uint16(1024))

	result, err = harness.HandlePackets(frame4(
		t,
		remoteAddress4,
		poolAddress,
		tcpSegment{SrcPort: 443, DstPort: outbound.SrcPort, SYN: true, ACK: true},
	))
	require.NoError(t, err)
	returned := soleOutput(t, result)
	ipv6, ok := returned.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
	require.True(t, ok, "the remote's reply must leave as IPv6")
	require.Equal(t, clientAddress, ipv6.DstIP.String())
	require.Equal(t, remoteAddress6, ipv6.SrcIP.String())
	inbound, ok := returned.Layer(layers.LayerTypeTCP).(*layers.TCP)
	require.True(t, ok, "the remote's reply must keep its TCP segment")
	require.Equal(t, layers.TCPPort(80), inbound.DstPort)
	require.Equal(t, layers.TCPPort(443), inbound.SrcPort)
}

// Test_NAT64sService_UpdateConfig_MissingMapIsRefused verifies that a
// config naming a session map nobody created is refused as a failed
// precondition naming the map, and publishes nothing: the module links
// maps, the map service creates them.
func Test_NAT64sService_UpdateConfig_MissingMapIsRefused(t *testing.T) {
	_, _, _, service := setupNAT64sHarness(t)
	ctx := t.Context()

	_, err := service.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: sessionConfig("sessions"),
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "nat64state_map:sessions")

	list, err := service.ListConfigs(ctx, &nat64spb.ListConfigsRequest{})
	require.NoError(t, err)
	require.Empty(t, list.GetConfigs(), "the refused config must publish nothing")
}

// Test_NAT64sService_UpdateConfig_RefusesTheMapOfAPublishedConfig verifies
// that a session map a published config links is refused for another one,
// whoever published the linking config.
//
// A control plane that starts over holds no record of the configs its
// predecessor published. The published configuration stands in for them:
// the refusal names the holder, and with that config deleted the map is
// free for the next one.
func Test_NAT64sService_UpdateConfig_RefusesTheMapOfAPublishedConfig(t *testing.T) {
	_, agent, maps, earlier := setupNAT64sHarness(t)
	ctx := t.Context()
	createSessionMap(t, maps, "sessions")
	_, err := earlier.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: sessionConfig("sessions"),
	})
	require.NoError(t, err)

	// A second config of the same control plane is refused the same map.
	_, err = earlier.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t1",
		Config: sessionConfig("sessions"),
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, `"sessions" is linked by config "t0"`)

	// The restarted control plane: a service of its own over the same
	// dataplane, holding no record of the config.
	later := nat64s.NewNAT64sService(
		nat64s.NewBackend(agent, nat64s.NewMapRegistry(agent)),
	)
	_, err = later.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t1",
		Config: sessionConfig("sessions"),
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, `"sessions" is linked by config "t0"`)

	_, err = earlier.DeleteConfig(ctx, &nat64spb.DeleteConfigRequest{
		Name: "t0",
	})
	require.NoError(t, err)

	_, err = later.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t1",
		Config: sessionConfig("sessions"),
	})
	require.NoError(t, err, "a map nobody links anymore is free")
}

// Test_NAT64sService_DeleteConfig_LetsTheMapGo verifies that a config
// keeps its map for as long as it is published, the map service refusing
// to delete it meanwhile, and lets it go with its deletion.
func Test_NAT64sService_DeleteConfig_LetsTheMapGo(t *testing.T) {
	_, _, maps, service := setupNAT64sHarness(t)
	ctx := t.Context()
	createSessionMap(t, maps, "sessions")
	_, err := service.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: sessionConfig("sessions"),
	})
	require.NoError(t, err)

	_, err = maps.DeleteMap(ctx, &fwstatemappb.DeleteMapRequest{
		Name: "sessions",
	})
	require.Equal(
		t,
		codes.FailedPrecondition,
		status.Code(err),
		"a published config keeps its map where it is",
	)

	_, err = service.DeleteConfig(ctx, &nat64spb.DeleteConfigRequest{
		Name: "t0",
	})
	require.NoError(t, err)

	_, err = maps.DeleteMap(ctx, &fwstatemappb.DeleteMapRequest{
		Name: "sessions",
	})
	require.NoError(t, err)
}

// Test_SessionMap_AttachedLayerKeepsTheSessions verifies, through the map
// service's handlers, what an operator driving a live instance's map sees:
// the statistics of both tables, a layer attached to a live map, a session
// of the layer before still answering and moving to the attached one as it
// does, and a sweep reclaiming the layer before once its last deadline has
// passed.
func Test_SessionMap_AttachedLayerKeepsTheSessions(t *testing.T) {
	harness, agent, maps, service := setupNAT64sHarness(t)
	ctx := t.Context()
	createSessionMap(t, maps, "sessions")
	_, err := service.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: sessionConfig("sessions"),
	})
	require.NoError(t, err)
	wireNAT64sPipeline(t, harness, agent, "t0")

	// open sends the client's SYN from a port and returns the external
	// port the session was given.
	open := func(port layers.TCPPort) layers.TCPPort {
		t.Helper()
		result, err := harness.HandlePackets(frame6(
			t,
			clientAddress,
			remoteAddress6,
			tcpSegment{SrcPort: port, DstPort: 443, SYN: true},
		))
		require.NoError(t, err)
		return soleOutput(t, result).Layer(layers.LayerTypeTCP).(*layers.TCP).SrcPort
	}
	// answer sends the remote's SYN-ACK to the session's external port and
	// returns what leaves for the client.
	answer := func(external layers.TCPPort) gopacket.Packet {
		t.Helper()
		result, err := harness.HandlePackets(frame4(
			t,
			remoteAddress4,
			poolAddress,
			tcpSegment{SrcPort: 443, DstPort: external, SYN: true, ACK: true},
		))
		require.NoError(t, err)
		return soleOutput(t, result)
	}

	first := open(80)
	returned := answer(first)
	require.Equal(t, clientAddress, returned.Layer(layers.LayerTypeIPv6).(*layers.IPv6).DstIP.String())

	// One session, one entry in each table.
	lan, wan := sessionMapStats(t, maps)
	require.Equal(t, uint64(1), lan.GetTotalElements())
	require.Equal(t, uint64(1), wan.GetTotalElements())
	require.Equal(t, uint32(1), lan.GetLayerCount())

	// An operator attaches a layer, which becomes the head of both tables.
	_, err = maps.InsertLayer(ctx, &fwstatemappb.InsertLayerRequest{
		Name:             "sessions",
		IndexSize:        1024,
		ExtraBucketCount: 64,
	})
	require.NoError(t, err)
	lan, wan = sessionMapStats(t, maps)
	require.Equal(t, uint32(2), lan.GetLayerCount())
	require.Equal(t, uint32(2), wan.GetLayerCount())
	require.Equal(t, uint64(0), lan.GetTotalElements(), "the attached layer is empty")

	// The session of the layer before keeps answering, and its refresh
	// moves it to the attached layer; a session opened afterwards lands
	// there directly.
	returned = answer(first)
	require.Equal(t, clientAddress, returned.Layer(layers.LayerTypeIPv6).(*layers.IPv6).DstIP.String())
	lan, wan = sessionMapStats(t, maps)
	require.Equal(t, uint64(1), lan.GetTotalElements())
	require.Equal(t, uint64(1), wan.GetTotalElements())
	second := open(81)
	answer(second)
	lan, wan = sessionMapStats(t, maps)
	require.Equal(t, uint64(2), lan.GetTotalElements())
	require.Equal(t, uint64(2), wan.GetTotalElements())

	// The layer before keeps its entry of the moved session until that
	// entry's deadline passes: a sweep reclaims nothing yet.
	maps.SweepStaleLayers(ctx)
	lan, _ = sessionMapStats(t, maps)
	require.Equal(t, uint32(2), lan.GetLayerCount())

	// Past the lifetime of every entry it held the layer has drained, and
	// the sweep reclaims it from both tables.
	now, ok := agent.DPConfig().CurrentTime()
	require.True(t, ok)
	harness.SetCurrentTime(time.Unix(0, int64(now)).Add(4 * time.Hour))
	maps.SweepStaleLayers(ctx)
	lan, wan = sessionMapStats(t, maps)
	require.Equal(t, uint32(1), lan.GetLayerCount())
	require.Equal(t, uint32(1), wan.GetLayerCount())
	require.Equal(t, uint32(0), lan.GetStaleLayerCount())
	require.Equal(t, uint32(0), wan.GetStaleLayerCount())
}

// Test_NAT64sService_UpdateConfig_OversizedArraysReportResourceExhausted
// verifies that a config whose pool or prefix list the agent's zone has no
// room for is refused as the resource running out, and publishes nothing.
func Test_NAT64sService_UpdateConfig_OversizedArraysReportResourceExhausted(t *testing.T) {
	_, _, _, service := setupNAT64sHarnessInZone(t, datasize.MB)
	ctx := t.Context()

	// The pool takes more than the zone holds: 300,000 entries, four
	// bytes each. The prefixes cannot: a config holds at most a few, and
	// more is refused as an invalid argument before anything is allocated.
	const entries = 300_000

	pool := make([]*commonpb.IPv4Address, 0, entries)
	for number := range entries {
		pool = append(pool, &commonpb.IPv4Address{
			Addr: uint32(0x0a000000) + uint32(number),
		})
	}
	for _, tc := range []struct {
		name    string
		config  *nat64spb.Config
		refused string
	}{
		{
			name:    "pool",
			config:  &nat64spb.Config{Prefixes: sessionConfig("s0").GetPrefixes(), Pool: pool, Map: "s0"},
			refused: "failed to allocate the pool",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
				Name:   "t0",
				Config: tc.config,
			})
			require.Error(t, err)
			require.Equal(
				t,
				codes.ResourceExhausted,
				status.Code(err),
				"a config the zone has no room for must say so",
			)
			require.ErrorContains(
				t,
				err,
				tc.refused,
				"the list the zone could not hold must be the one named",
			)
		})
	}

	list, err := service.ListConfigs(ctx, &nat64spb.ListConfigsRequest{})
	require.NoError(t, err)
	require.Empty(t, list.GetConfigs(), "the refused configs must publish nothing")
}
