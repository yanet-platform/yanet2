package unrdupfb_test

import (
	"net/netip"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	unrdupfb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

// address keeps the supplied address in its original family.
func address(value string) *commonfb.IPAddressT {
	return commonfb.NewIPAddressFromAddr(netip.MustParseAddr(value))
}

// wireConfig serves one VIP at the upper port limit from an IPv4 source.
func wireConfig() *unrdupfb.ConfigT {
	return &unrdupfb.ConfigT{
		SourceV4: commonfb.NewIPv4Network(xnetip.MustParseNetwork4("10.0.0.1/32")),
		Services: []*unrdupfb.ServiceT{{
			ModuleIncarnation: append([]byte{1}, make([]byte, 31)...), Ingress: "port0", FanoutRate: 1, FanoutBurst: 2, Locals: []*commonfb.IPAddressT{}, Vip: address("192.0.2.1"),
			Peers:     []*commonfb.IPAddressT{address("10.0.0.10")},
			Endpoints: []*unrdupfb.EndpointT{{VsIncarnation: append([]byte{2}, make([]byte, 31)...), Port: 65535, Protocol: unrdupfb.ProtocolPROTOCOL_TCP}},
		}},
	}
}

// Test_ReadConfig_Endpoints verifies that a service may offer both transports
// on a port, but another service cannot claim either on the same VIP.
func Test_ReadConfig_Endpoints(t *testing.T) {
	const (
		tcp = unrdupfb.ProtocolPROTOCOL_TCP
		udp = unrdupfb.ProtocolPROTOCOL_UDP
	)
	for _, tc := range []struct {
		name     string
		port     uint32
		protocol unrdupfb.Protocol
		otherVIP string
		problem  string
	}{
		{"zero port", 0, tcp, "", "endpoints[1]: port"},
		{"oversized port", 65536, tcp, "", "endpoints[1]: port"},
		{"missing protocol", 80, 0, "", "endpoints[1]: protocol"},
		{"negative protocol", 80, -1, "", "endpoints[1]: protocol"},
		{"unknown protocol", 80, 257, "", "endpoints[1]: protocol"},
		{"duplicate transport", 65535, tcp, "", "endpoints[1]: endpoint 65535 is listed twice"},
		{"both transports in one service", 65535, udp, "", ""},
		{"same endpoint in two services", 65535, tcp, "192.0.2.1", "already served"},
		{"mapped VIP", 65535, udp, "::ffff:192.0.2.1", "IPv4-mapped"},
		{"same VIP on another port", 1, tcp, "192.0.2.1", ""},
		{"same port on another VIP", 65535, udp, "2001:db8::1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := wireConfig()
			endpoint := &unrdupfb.EndpointT{VsIncarnation: append([]byte{2}, make([]byte, 31)...), Port: tc.port, Protocol: tc.protocol}
			if tc.otherVIP == "" {
				service := config.Services[0]
				service.Endpoints = append(service.Endpoints, endpoint)
			} else {
				config.Services = append(config.Services, &unrdupfb.ServiceT{
					ModuleIncarnation: append([]byte{1}, make([]byte, 31)...), Ingress: "port0", FanoutRate: 1, FanoutBurst: 2, Locals: []*commonfb.IPAddressT{}, Vip: address(tc.otherVIP), Peers: config.Services[0].Peers,
					Endpoints: []*unrdupfb.EndpointT{endpoint},
				})
			}
			request := fbtest.Receive(unrdupfb.NewUpdateConfigRequest("test", config, nil))
			settings, err := unrdupfb.ReadConfig(request.Config(nil))
			if tc.problem != "" {
				require.ErrorContains(t, err, tc.problem)
				return
			}
			require.NoError(t, err)
			shown := fbtest.Receive(unrdupfb.NewShowConfigResponse("test", settings))
			require.Equal(t, config, shown.Config(nil).UnPack())
		})
	}
}

// Test_ReadConfig_Addresses verifies that absent fields, invalid addresses
// and duplicate peers are rejected before the configuration is published.
func Test_ReadConfig_Addresses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*unrdupfb.ServiceT)
		problem string
	}{
		{"missing VIP", func(service *unrdupfb.ServiceT) { service.Vip = nil }, "vip:"},
		{"VIP with three octets", func(service *unrdupfb.ServiceT) { service.Vip.Addr = service.Vip.Addr[:3] }, "vip: invalid IP address length"},
		{"unspecified VIP", func(service *unrdupfb.ServiceT) { service.Vip = address("::") }, "vip must not be unspecified"},
		{"missing peers", func(service *unrdupfb.ServiceT) { service.Peers = nil }, "peers are required"},
		{"missing endpoints", func(service *unrdupfb.ServiceT) { service.Endpoints = nil }, "at least one endpoint"},
		{"peer without octets", func(service *unrdupfb.ServiceT) { service.Peers[0].Addr = nil }, "peers[0]: invalid IP address length"},
		{"unspecified peer", func(service *unrdupfb.ServiceT) { service.Peers[0] = address("::ffff:0.0.0.0") }, "peers[0]: address must not be unspecified"},
		{"peer repeated after unmapping", func(service *unrdupfb.ServiceT) {
			service.Peers = append(service.Peers, address("::ffff:10.0.0.10"))
		}, "peers[1]: address must not be unspecified or IPv4-mapped"},
		{"IPv6 peer missing its source", func(service *unrdupfb.ServiceT) { service.Peers[0] = address("2001:db8::1") }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := wireConfig()
			tc.change(config.Services[0])
			request := fbtest.Receive(unrdupfb.NewUpdateConfigRequest("test", config, nil))
			_, err := unrdupfb.ReadConfig(request.Config(nil))
			if tc.problem == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.problem)
			}
		})
	}
}

// Test_ReadConfig_Sources verifies that both families require contiguous
// masks and a nonzero network after clearing host bits.
func Test_ReadConfig_Sources(t *testing.T) {
	for _, tc := range []struct {
		name, source4, source6, problem string
	}{
		{"missing IPv4 source", "", "", ""},
		{"unspecified IPv4", "0.0.0.0/32", "", "source_v4"},
		{"zero IPv4 mask", "10.0.0.1/0", "", "source_v4"},
		{"scattered IPv4 mask", "10.0.0.1/255.0.255.0", "", "contiguous"},
		{"zero IPv6 mask", "10.0.0.1", "2001:db8::1/0", "source_v6"},
		{"mapped IPv6", "10.0.0.1", "::ffff:10.0.0.0/120", "IPv4-mapped"},
		{"scattered IPv6 mask", "10.0.0.1", "2001:db8::/ffff:ffff:ffff:0:ffff::", "contiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := wireConfig()
			config.SourceV4 = nil
			if tc.source4 != "" {
				config.SourceV4 = commonfb.NewIPv4Network(xnetip.MustParseNetwork4(tc.source4))
			}
			if tc.source6 != "" {
				config.SourceV6 = commonfb.NewIPv6Network(xnetip.MustParseNetwork6(tc.source6))
			}
			request := fbtest.Receive(unrdupfb.NewUpdateConfigRequest("test", config, nil))
			settings, err := unrdupfb.ReadConfig(request.Config(nil))
			if tc.problem == "" {
				require.NoError(t, err)
				require.True(t, settings.SourceV4.Addr().IsUnspecified())
				return
			}
			require.ErrorContains(t, err, tc.problem)
		})
	}
}

// Test_ReadConfig_SharedVectors verifies that repeating the same service
// cannot expand its endpoint and peer lists beyond the input budget.
func Test_ReadConfig_SharedVectors(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	service := wireConfig().Services[0].Pack(builder)
	offsets := make([]flatbuffers.UOffsetT, 128)
	for idx := range offsets {
		offsets[idx] = service
	}
	services := builder.CreateVectorOfTables(offsets)
	unrdupfb.ConfigStart(builder)
	unrdupfb.ConfigAddServices(builder, services)
	builder.Finish(unrdupfb.ConfigEnd(builder))
	_, err := unrdupfb.ReadConfig(unrdupfb.GetRootAsConfig(builder.FinishedBytes(), 0))
	require.ErrorContains(t, err, "expanded vectors")
}
