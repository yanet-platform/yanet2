//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"net/netip"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// Test_L3BModule_GRESource checks the accepted source policy against the
// complete GRE and IPIP frames for every client and real family pair.
func Test_L3BModule_GRESource(t *testing.T) {
	for _, mode := range []pb.Encapsulation{pb.EncapsulationGre, pb.EncapsulationIpip} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Run("IPv4", func(t *testing.T) { checkGRESource(t, mode, "192.0.2.1", "198.51.100.10") })
			t.Run("IPv6", func(t *testing.T) { checkGRESource(t, mode, "2001:db8:5:6:1234:5678:ab89:cdfe", "2001:db8:ffff::10") })
		})
	}
}

func checkGRESource(t *testing.T, mode pb.Encapsulation, source, destination string) {
	t.Helper()
	const base4 = "198.51.100.37"
	const override = "123.0.12.0"
	const real4 = "203.0.113.91"
	const base = "2001:db8:1:2:1111:2222:3333:1234"
	const raw = "2001:db8:aaaa:bbbb:ccdd:eeff:1122:3344"
	const real6 = "2001:db8:2::1"
	// The client bytes are c0000201 and 12345678 XOR ab89cdfe = b9bd9b86.
	// Literal addresses keep the oracle independent of the splice algorithm.
	cases := []struct {
		name   string
		real   string
		prefix *uint32
		ipv4   string
		ipv6   string
	}{
		{"base", real6, nil, "2001:db8:1:2:c000:201:3333:1234", "2001:db8:1:2:b9bd:9b86:3333:1234"},
		{"p64", real6, new(uint32(64)), "2001:db8:aaaa:bbbb:c000:201:1122:1234", "2001:db8:aaaa:bbbb:b9bd:9b86:1122:1234"},
		{"p66", real6, new(uint32(66)), "2001:db8:aaaa:bbbb:ccc0:2:122:1234", "2001:db8:aaaa:bbbb:ccb9:bd9b:8622:1234"},
		{"p77", real6, new(uint32(77)), "2001:db8:aaaa:bbbb:ccdd:c000:201:1234", "2001:db8:aaaa:bbbb:ccdd:b9bd:9b86:1234"},
		{"p80", real6, new(uint32(80)), "2001:db8:aaaa:bbbb:ccdd:c000:201:1234", "2001:db8:aaaa:bbbb:ccdd:b9bd:9b86:1234"},
		{"p81", real6, new(uint32(81)), "2001:db8:aaaa:bbbb:ccdd:eec0:2:144", "2001:db8:aaaa:bbbb:ccdd:eeb9:bd9b:8644"},
		{"p95", real6, new(uint32(95)), "2001:db8:aaaa:bbbb:ccdd:eeff:c000:201", "2001:db8:aaaa:bbbb:ccdd:eeff:b9bd:9b86"},
		{"p103", real6, new(uint32(103)), "2001:db8:aaaa:bbbb:ccdd:eeff:11c0:2", "2001:db8:aaaa:bbbb:ccdd:eeff:11b9:bd9b"},
		{"p119", real6, new(uint32(119)), "2001:db8:aaaa:bbbb:ccdd:eeff:1122:33c0", "2001:db8:aaaa:bbbb:ccdd:eeff:1122:33b9"},
		{"p126", real6, new(uint32(126)), raw, raw},
		{"p128", real6, new(uint32(128)), raw, raw},
		{"omitted", real6, nil, raw, raw},
		{"base4", real4, nil, base4, base4},
		{"override4", real4, nil, override, override},
	}
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplane(t)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryRequirements = xcfg.MustNonZero(32 * datasize.MB)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(delivery))
	require.NoError(t, err)
	dataplane.BindModule(t, module)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.WaitForHandlers(true))
	module.RegisterService(server)
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close(); <-served })
	connection, err := grpc.NewClient("passthrough:///l3b", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := pb.NewL3bServiceClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.KindService, "parent")})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)
	bindings := &pb.BindingListT{}
	vip := netip.MustParseAddr(destination)
	for idx, tc := range cases {
		service := &pb.VirtualServiceT{
			Name:            tc.name,
			Parent:          &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation},
			Key:             &pb.VsKeyT{Vip: vip.AsSlice(), Port: new(uint32(8000 + idx))},
			Scheduler:       new(pb.SchedulerHash),
			MaxSessionSlots: new(uint32(1024)),
			Encapsulation:   new(mode),
			SourceBaseIpv4:  netip.MustParseAddr(base4).AsSlice(),
			SourceBaseIpv6:  netip.MustParseAddr(base).AsSlice(),
			Reals:           &pb.RealListT{Members: []*pb.RealT{{Key: &pb.RealKeyT{DestinationAddress: netip.MustParseAddr(tc.real).AsSlice()}}}},
		}
		if tc.name == "override4" {
			service.SourceOverrideIpv4 = netip.MustParseAddr(override).AsSlice()
		}
		if tc.prefix != nil || tc.name == "omitted" {
			service.SourceTemplateIpv6 = &pb.Ipv6SourceTemplateT{Address: netip.MustParseAddr(raw).AsSlice(), PrefixLength: tc.prefix}
		}
		assignReals(service)
		created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{
			Vs:                  service,
			Permit:              permit(pb.KindVirtualService, tc.name),
			InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err, tc.name)
		reference := &pb.ObjectRefT{Name: tc.name, Incarnation: created.Accepted.Incarnation}
		bindings.Members = append(bindings.Members, reference)
		state, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: tc.name})
		require.NoError(t, err)
		require.Len(t, state.Page.Reals, 1)
		target := state.Page.Reals[0].Real
		_, err = pb.Call(ctx, client.UpdateRealServerState, &pb.UpdateRealServerStateRequestT{
			Name:          tc.name,
			ExpectedToken: created.Accepted.Token,
			Targets:       []*pb.SetStateT{{Real: target, Enabled: new(true)}},
		})
		require.NoError(t, err)
		publishReals(t, client, reference, 1)
	}
	_, err = pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{
		Config: &pb.ModuleConfigT{Name: "test", Services: checkedService(t, client, &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, bindings.Members...)},
		Permit: permit(pb.KindModuleConfig, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: tc.name})
			require.NoError(t, err)
			accepted, _, _, err := pb.DecodeVirtualState(snapshot.Page.Chunk)
			require.NoError(t, err)
			require.Equal(t, mode, pb.Value(accepted.Encapsulation))
			require.Equal(t, netip.MustParseAddr(base4).AsSlice(), accepted.SourceBaseIpv4)
			if tc.name == "override4" {
				require.Equal(t, netip.MustParseAddr(override).AsSlice(), accepted.SourceOverrideIpv4)
			} else {
				require.Nil(t, accepted.SourceOverrideIpv4)
			}
			require.Equal(t, netip.MustParseAddr(base).AsSlice(), accepted.SourceBaseIpv6)
			template := accepted.SourceTemplateIpv6
			if tc.prefix == nil && tc.name != "omitted" {
				require.Nil(t, template)
			} else {
				require.NotNil(t, template)
				require.Equal(t, netip.MustParseAddr(raw).AsSlice(), template.Address)
				prefix := tc.prefix
				if prefix == nil {
					prefix = new(uint32(128))
				}
				require.Equal(t, prefix, template.PrefixLength)
			}
			var flags layers.IPv4Flag
			if vip.Is4() && tc.real == real4 {
				flags = layers.IPv4EvilBit // Reserved bit, with and without DF.
				if tc.name == "override4" {
					flags |= layers.IPv4DontFragment
				}
			}
			port := uint16(8000 + idx)
			frame := greSourceFrame(t, source, vip, port, flags, 12345, []byte("GRE source policy payload"))
			outerSource := tc.ipv6
			if vip.Is4() {
				outerSource = tc.ipv4
				require.Equal(t, uint16(flags)<<13, binary.BigEndian.Uint16(frame[20:22]))
			}
			outer := netip.MustParseAddr(outerSource)
			real := netip.MustParseAddr(tc.real)
			want := expectedTunnelFrame(frame, mode, outer, real)
			space := uint16(len(want) - len(frame))
			check := tunnelAccounting(t, ctx, client, tc.name)
			refused, err := dataplane.SegmentedRoundWithHeadroom(0, 0, []uint16{space - 1}, [][]byte{frame})
			require.NoError(t, err)
			require.Empty(t, refused.Output)
			require.Equal(t, [][]byte{frame}, refused.Drop)
			check(len(frame), 0, "encap_buffer", 0)
			if real.Is4() || tc.name == "base" {
				// IPv6 excludes its own header from the payload length.
				overhead := int(space)
				if real.Is6() {
					overhead -= 40
				}
				const maxFrame = math.MaxUint16 - int(helperproto.MbufHeadroom)
				for _, length := range []int{65536, 65535, maxFrame - 14 + overhead} {
					if length-overhead > 65535 && vip.Is4() {
						continue
					}
					innerHeader := 40
					if vip.Is4() {
						innerHeader = 20
					}
					payload := make([]byte, length-overhead-innerHeader-8)
					for idx := range payload {
						payload[idx] = byte(idx*17 + 3)
					}
					large := greSourceFrame(t, source, vip, port, flags, 12346, payload)
					require.Len(t, large, 14+length-overhead)
					segments := [][]byte{large[:128], large[128:]}
					refused, err := dataplane.WholeSegmentedRound(0, 0, segments)
					require.ErrorIs(t, err, nativetest.ErrRefused)
					require.ErrorIs(t, err, syscall.EINVAL)
					require.Nil(t, refused)
					result, err := dataplane.WholeSegmentedRound(0, 0, [][]byte{large})
					if len(large) > maxFrame {
						require.ErrorIs(t, err, nativetest.ErrRefused)
						require.ErrorIs(t, err, syscall.EINVAL)
						require.Nil(t, result)
						both, err := dataplane.SegmentedRoundWithHeadroom(0, 0, []uint16{0}, [][]byte{large})
						require.ErrorIs(t, err, nativetest.ErrRefused)
						require.ErrorIs(t, err, syscall.EINVAL)
						require.Nil(t, both)
						continue
					}
					require.NoError(t, err)
					expected := expectedTunnelFrame(large, mode, outer, real)
					require.Len(t, expected, maxFrame+int(space))
					require.Empty(t, result.Drop)
					require.Equal(t, [][]byte{expected}, result.Output)
					check(len(large), len(expected), "", 12346)
				}
			}
			result, err := dataplane.SegmentedRoundWithHeadroom(0, 0, []uint16{space}, [][]byte{frame})
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Equal(t, [][]byte{want}, result.Output)
			require.Len(t, result.OutputDescriptors, 1)
			descriptor := result.OutputDescriptors[0]
			require.Zero(t, descriptor.Headroom)
			require.EqualValues(t, 14, descriptor.NetworkOffset)
			if tc.real == real4 {
				require.EqualValues(t, 34, descriptor.TransportOffset)
				require.EqualValues(t, want[23], descriptor.TransportType)
			} else {
				require.EqualValues(t, 54, descriptor.TransportOffset)
				require.EqualValues(t, want[20], descriptor.TransportType)
			}
			check(len(frame), len(want), "", 12345)
		})
	}
}

// tunnelAccounting compares each handoff or refusal with the preceding RPC snapshot.
func tunnelAccounting(t *testing.T, ctx context.Context, client *pb.L3bServiceClient, name string) func(int, int, string, uint32) {
	t.Helper()
	type pair = [2]uint64
	type metrics = map[string]pair
	read := func() [4]*pb.CounterGroupT {
		t.Helper()
		service, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: name})
		require.NoError(t, err)
		require.True(t, service.Page.End.Complete)
		require.Len(t, service.Page.Groups, 2)
		module, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: "test"})
		require.NoError(t, err)
		require.True(t, module.Page.End.Complete)
		require.Len(t, module.Page.Groups, 3)
		groups := [4]*pb.CounterGroupT{service.Page.Groups[0], service.Page.Groups[1], module.Page.Groups[0], module.Page.Groups[1]}
		require.Equal(t, "vs", string(groups[0].SemanticId))
		require.Equal(t, "module", string(groups[2].SemanticId))
		require.Equal(t, "module:reasons", string(groups[3].SemanticId))
		for idx, width := range []int{19, 15, 3, 48} {
			group := groups[idx]
			require.Equal(t, pb.AvailabilityAvailable, group.Availability)
			require.NotEmpty(t, group.AccumulationId)
			require.Len(t, group.Values, width)
			require.Equal(t, module.Page.TargetPublication, group.Provenance)
		}
		require.Equal(t, "forwarded", groups[1].Values[0].Metric)
		return groups
	}
	before := read()
	var expected [4]metrics
	for idx, group := range before {
		expected[idx] = metrics{}
		for _, value := range group.Values {
			require.NotContains(t, expected[idx], value.Metric)
			expected[idx][value.Metric] = pair{pb.Value(value.Packets), pb.Value(value.Bytes)}
		}
		if idx != 2 {
			require.Contains(t, expected[idx], "encap_length")
			require.Contains(t, expected[idx], "encap_buffer")
		}
	}
	add := func(group metrics, metric string, length int) {
		t.Helper()
		require.Contains(t, group, metric)
		previous := group[metric]
		group[metric] = pair{previous[0] + 1, previous[1] + uint64(length)}
	}
	var sessions []uint32
	return func(input, output int, reason string, clientPort uint32) {
		t.Helper()
		add(expected[0], "incoming", input)
		add(expected[1], "incoming", input)
		add(expected[2], "rx", input)
		if reason == "" {
			sessions = append(sessions, clientPort)
			add(expected[0], "forwarded", output)
			add(expected[1], "forwarded", output)
			add(expected[2], "tx", output)
		} else {
			add(expected[0], "drop", input)
			add(expected[1], "drop", input)
			add(expected[2], "drop", input)
			for _, idx := range []int{0, 1, 3} {
				add(expected[idx], reason, input)
			}
		}
		pins, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: name})
		require.NoError(t, err)
		require.True(t, pins.Page.Complete)
		var ports []uint32
		for _, record := range pins.Page.Records {
			ports = append(ports, pb.Value(record.Key.ClientPort))
		}
		require.ElementsMatch(t, sessions, ports)
		for idx, group := range read() {
			require.Equal(t, before[idx].SemanticId, group.SemanticId)
			require.Equal(t, before[idx].AccumulationId, group.AccumulationId)
			actual := metrics{}
			for _, value := range group.Values {
				require.NotNil(t, value.Packets)
				require.NotNil(t, value.Bytes)
				actual[value.Metric] = pair{*value.Packets, *value.Bytes}
			}
			require.Equal(t, expected[idx], actual, "group %d after %s", idx, reason)
		}
	}
}

// expectedTunnelFrame builds the outer headers independently of the dataplane.
func expectedTunnelFrame(frame []byte, mode pb.Encapsulation, source, real netip.Addr) []byte {
	inner := frame[14:]
	protocol, lifetime := byte(41), byte(53)
	if inner[0]>>4 == 4 {
		protocol, lifetime = 4, 37
	}
	var gre []byte
	if mode == pb.EncapsulationGre {
		protocol = 47
		gre = []byte{0, 0, frame[12], frame[13]}
	}
	length := len(gre) + len(inner)
	want := make([]byte, 14)
	copy(want[:12], frame[:12])
	if real.Is4() {
		copy(want[12:], []byte{0x08, 0x00})
		header := make([]byte, 20)
		header[0], header[1] = 0x45, 0x5e
		binary.BigEndian.PutUint16(header[2:4], uint16(20+length))
		if inner[0]>>4 == 4 {
			header[1] = 0xab
			binary.BigEndian.PutUint16(header[4:6], 0x4321)
			header[6] = inner[6] & 0x40
		} else {
			binary.BigEndian.PutUint16(header[4:6], 1)
		}
		header[8], header[9] = lifetime, protocol
		copy(header[12:16], source.AsSlice())
		copy(header[16:20], real.AsSlice())
		// Only the final IPv4 header contributes, including its cleared reserved bit.
		var sum uint32
		for idx := 0; idx < len(header); idx += 2 {
			sum += uint32(binary.BigEndian.Uint16(header[idx:]))
		}
		for sum > 0xffff {
			sum = (sum & 0xffff) + (sum >> 16)
		}
		binary.BigEndian.PutUint16(header[10:12], ^uint16(sum))
		want = append(want, header...)
	} else {
		copy(want[12:], []byte{0x86, 0xdd})
		header := make([]byte, 40)
		if inner[0]>>4 == 4 {
			copy(header[:4], []byte{0x6a, 0xb0, 0, 0})
		} else {
			copy(header[:4], []byte{0x65, 0xea, 0xbc, 0xde})
		}
		binary.BigEndian.PutUint16(header[4:6], uint16(length))
		header[6], header[7] = protocol, lifetime
		copy(header[8:24], source.AsSlice())
		copy(header[24:40], real.AsSlice())
		want = append(want, header...)
	}
	want = append(want, gre...)
	return append(want, inner...)
}

// greSourceFrame avoids Ethernet padding and distinguishes copied header
// fields from the usual zero traffic class and 64-hop defaults.
func greSourceFrame(t *testing.T, source string, vip netip.Addr, port uint16, flags layers.IPv4Flag, clientPort layers.UDPPort, payload []byte) []byte {
	t.Helper()
	ethernet := &layers.Ethernet{SrcMAC: net.HardwareAddr{0, 1, 2, 3, 4, 5}, DstMAC: net.HardwareAddr{6, 7, 8, 9, 10, 11}}
	datagram := &layers.UDP{SrcPort: clientPort, DstPort: layers.UDPPort(port)}
	var network gopacket.SerializableLayer
	if vip.Is4() {
		ethernet.EthernetType = layers.EthernetTypeIPv4
		header := &layers.IPv4{Version: 4, TOS: 0xab, Id: 0x4321, Flags: flags, TTL: 37, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP(source).To4(), DstIP: vip.AsSlice()}
		require.NoError(t, datagram.SetNetworkLayerForChecksum(header))
		network = header
	} else {
		ethernet.EthernetType = layers.EthernetTypeIPv6
		header := &layers.IPv6{Version: 6, TrafficClass: 0x5e, FlowLabel: 0xabcde, HopLimit: 53, NextHeader: layers.IPProtocolUDP, SrcIP: net.ParseIP(source), DstIP: vip.AsSlice()}
		require.NoError(t, datagram.SetNetworkLayerForChecksum(header))
		network = header
	}
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, ethernet, network, datagram, gopacket.Payload(payload)))
	return buffer.Bytes()
}
