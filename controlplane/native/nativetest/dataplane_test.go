//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"math"
	"net"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
)

// udpFrame returns an Ethernet frame of an IPv4 UDP datagram without
// payload, which the dataplane parses.
func udpFrame(t *testing.T) []byte {
	t.Helper()
	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.IPv4(192, 0, 2, 1),
		DstIP:    net.IPv4(198, 51, 100, 1),
	}
	udp := &layers.UDP{SrcPort: 12345, DstPort: 53}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02},
			DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01},
			EthernetType: layers.EthernetTypeIPv4,
		},
		ip,
		udp,
	).Data()
}

// publishPipeline publishes through the dataplane a plain device whose
// input runs the pipeline, of functions running the chains of modules.
func publishPipeline(t testing.TB, dataplane *nativetest.Dataplane, modules []*layout.CpModule, owner *agent.Agent, chains ...cpconfig.ChainConfig) {
	t.Helper()
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	if len(modules) != 0 {
		require.NoError(t, cpconfig.UpdateModules(instance, modules, deliver))
	}
	var functions []string
	for _, chain := range chains {
		require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
			Name:   chain.Name,
			Chains: []cpconfig.FunctionChainConfig{{Chain: chain, Weight: 1}},
		}}, deliver))
		functions = append(functions, chain.Name)
	}
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "input", Functions: functions},
		{Name: "output"},
	}, deliver))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, deliver))
}

// newDataplane starts two workers with a plain port, loads the blackhole
// module and attaches an agent.
func newDataplane(t testing.TB) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     2,
		Devices:     []string{"port0"},
		Modules:     []string{"blackhole"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "native", uint64(8*datasize.MB))
	require.NoError(t, err)
	return dataplane, owner
}

// Test_Dataplane_Round_DropsThroughPublishedBlackhole verifies that a
// topology Go published and the helper delivered runs in the helper's
// rounds: a blackhole on the device's input drops every frame.
func Test_Dataplane_Round_DropsThroughPublishedBlackhole(t *testing.T) {
	dataplane, owner := newDataplane(t)
	module, err := cpconfig.NewBlackhole(owner, "sink")
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name:    "drop",
		Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "sink"}},
	})

	frame := udpFrame(t)
	result, err := dataplane.Round(1, 0, frame, frame)

	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{frame, frame}, result.Drop)
}

// serializeFrame returns the bytes of the layers with their lengths fixed,
// a raw payload kept as given however malformed.
func serializeFrame(t *testing.T, frame ...gopacket.SerializableLayer) []byte {
	t.Helper()
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, frame...))
	return buffer.Bytes()
}

// ipv6Frame returns an Ethernet frame of an IPv6 header of the next header
// followed by the payload.
func ipv6Frame(t *testing.T, next layers.IPProtocol, payload ...gopacket.SerializableLayer) []byte {
	t.Helper()
	return serializeFrame(t, append([]gopacket.SerializableLayer{
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
			DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
			EthernetType: layers.EthernetTypeIPv6,
		},
		&layers.IPv6{
			Version:    6,
			HopLimit:   64,
			NextHeader: next,
			SrcIP:      net.ParseIP("2001:db8::1"),
			DstIP:      net.ParseIP("2001:db8::2"),
		},
	}, payload...)...)
}

// ipv6ExtensionChainFrame returns an Ethernet frame of an IPv6 header
// whose payload of the length given is a Hop-by-Hop extension chain laid
// out as the parser walks it.
//
// The first stub, a next header and an extension length, sits at the
// payload start and every next one (1 + extension length) * 8 bytes after
// the one before; the bytes between stubs stay zero, which the walk never
// reads.
func ipv6ExtensionChainFrame(t *testing.T, payloadLength int, stubs [][2]byte) []byte {
	t.Helper()
	chain := make([]byte, payloadLength)
	offset := 0
	for _, stub := range stubs {
		require.Less(t, offset+1, len(chain), "each stub fits the payload: the walk reads it before advancing")
		copy(chain[offset:], stub[:])
		offset += (1 + int(stub[1])) * 8
	}
	return ipv6Frame(t, layers.IPProtocolIPv6HopByHop, gopacket.Payload(chain))
}

// Test_Dataplane_ParseFrames_IPv6ExtensionChains verifies that the parser
// walks a Hop-by-Hop chain within the payload the frame declares: a chain
// ending exactly there parses, while one advancing past it, or past 65535
// bytes, where a wrapping cursor would walk the chain again, is refused.
func Test_Dataplane_ParseFrames_IPv6ExtensionChains(t *testing.T) {
	hopByHop := byte(layers.IPProtocolIPv6HopByHop)
	// The 32 stubs of 2048 bytes each take the cursor past 65535 inside
	// the largest frame a packet's buffer holds: with the headroom before
	// it, the buffer is 65535 bytes long. The Ethernet and IPv6 headers take
	// 54 bytes of the frame.
	largest := math.MaxUint16 - int(helperproto.MbufHeadroom) - 54
	wrapping := make([][2]byte, 32)
	for idx := range wrapping {
		wrapping[idx] = [2]byte{hopByHop, 255}
	}
	cases := []struct {
		name     string
		frame    []byte
		accepted bool
	}{
		{
			name:     "short chain ending at the declared payload",
			frame:    ipv6ExtensionChainFrame(t, 16, [][2]byte{{hopByHop, 0}, {byte(layers.IPProtocolNoNextHeader), 0}}),
			accepted: true,
		},
		{
			name:  "advance past the declared payload",
			frame: ipv6ExtensionChainFrame(t, 16, [][2]byte{{hopByHop, 255}}),
		},
		{
			name:  "advances summing past 65535 bytes",
			frame: ipv6ExtensionChainFrame(t, largest, wrapping),
		},
	}
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			verdicts, err := dataplane.ParseFrames(tc.frame)

			require.NoError(t, err)
			require.Equal(t, []bool{tc.accepted}, verdicts)
		})
	}
}

// Test_Dataplane_SegmentedRound_IPv6ExtensionChainCrossingSegmentIsRefused
// verifies that a Hop-by-Hop chain advancing past the first segment is
// refused instead of reading header bytes beyond it: the walk follows
// pointers into the first segment alone.
func Test_Dataplane_SegmentedRound_IPv6ExtensionChainCrossingSegmentIsRefused(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	// One stub, 256 bytes on.
	frame := ipv6ExtensionChainFrame(t, 300, [][2]byte{{byte(layers.IPProtocolIPv6HopByHop), 31}})
	require.Len(t, frame, 354)

	result, err := dataplane.SegmentedRound(0, 0, [][]byte{frame[:200], frame[200:]})

	require.ErrorIs(t, err, nativetest.ErrRefused)
	require.Nil(t, result)
}

// Test_Dataplane_SegmentedRound_NonInitialFragmentAcrossSegmentsParses
// verifies that the parser accepts a non-initial fragment whose transport
// header region crosses a segment boundary, and that the round returns its
// first segment.
func Test_Dataplane_SegmentedRound_NonInitialFragmentAcrossSegmentsParses(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	frame := ipv6Frame(t, layers.IPProtocolIPv6Fragment,
		&layers.IPv6Fragment{NextHeader: layers.IPProtocolTCP, FragmentOffset: 1},
		gopacket.Payload(make([]byte, 8)),
	)
	require.Len(t, frame, 70)

	result, err := dataplane.SegmentedRound(0, 0, [][]byte{frame[:64], frame[64:]})

	require.NoError(t, err)
	require.Equal(t, [][]byte{frame[:64]}, result.Drop)
}

// Test_Dataplane_SegmentedRound_IPv6ShortExtensionChainCarriesLastNextHeader
// verifies that a Hop-by-Hop chain ending exactly at the declared payload
// length parses with its last next header as the transport type.
func Test_Dataplane_SegmentedRound_IPv6ShortExtensionChainCarriesLastNextHeader(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	noNextHeader := layers.IPProtocolNoNextHeader
	frame := ipv6ExtensionChainFrame(t, 16, [][2]byte{
		{byte(layers.IPProtocolIPv6HopByHop), 0},
		{byte(noNextHeader), 0},
	})

	result, err := dataplane.SegmentedRound(0, 0, [][]byte{frame})

	require.NoError(t, err)
	require.Len(t, result.DropDescriptors, 1)
	require.Equal(t, uint16(noNextHeader), result.DropDescriptors[0].TransportType)
}
