package unrdup_test

import (
	"context"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/xnetip"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

func identity(value byte) []byte { result := make([]byte, 32); result[0] = value; return result }

// fakeBackend counts updates and records the sources and services of the
// last published config; it finds nothing to delete in the dataplane.
type fakeBackend struct {
	stored   *unrdup.ModuleConfig
	calls    int
	sources  []xnetip.Network
	services []unrdupshm.Service
}

func (m *fakeBackend) Apply(_ context.Context, name string, payload *unrdup.ModuleConfig, _ []byte, _ [][]byte) ([]byte, error) {
	if payload == nil {
		return nil, status.Error(codes.NotFound, name)
	}
	m.stored = payload
	m.calls++
	m.sources = payload.Sources()
	m.services = payload.Services
	return identity(7), nil
}

func (m *fakeBackend) List(context.Context) ([]string, error) { return nil, nil }
func (m *fakeBackend) Show(_ context.Context, name string) (*unrduppb.ShowConfigResponse, error) {
	if m.stored == nil {
		return nil, status.Error(codes.NotFound, name)
	}
	return &unrduppb.ShowConfigResponse{Name: name, Config: m.stored.ToProto(), Revision: identity(7)}, nil
}

// ipAddr returns the address message for valid address text.
func ipAddr(addr string) *commonpb.IPAddress {
	return commonpb.NewIPAddressFromAddr(netip.MustParseAddr(addr))
}

// ipv4Net returns the IPv4 network message for valid network text.
func ipv4Net(network string) *commonpb.IPv4Network {
	return commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4(network))
}

// ipv6Net returns the IPv6 network message for valid network text.
func ipv6Net(network string) *commonpb.IPv6Network {
	return commonpb.NewIPv6NetworkFrom6(xnetip.MustParseNetwork6(network))
}

// validConfig returns a config with both source families and one TCP
// service that the service accepts.
func validConfig() *unrduppb.Config {
	return &unrduppb.Config{
		SourceV4: ipv4Net("10.0.0.1/32"),
		SourceV6: ipv6Net("2001:db8:a::/128"),
		Services: []*unrduppb.Service{
			{
				Vip:    ipAddr("192.0.2.1"),
				Peers:  &unrduppb.AddressList{Members: []*commonpb.IPAddress{ipAddr("10.0.0.10")}},
				Locals: &unrduppb.AddressList{}, Ingress: "port0", Incarnation: identity(1), ModuleIncarnation: identity(2), FanoutRate: 1, FanoutBurst: 2,
				Endpoints: []*unrduppb.Endpoint{
					{Port: 443, Protocol: unrduppb.Protocol_PROTOCOL_TCP, VsIncarnation: identity(3)},
				},
			},
		},
	}
}

// Test_UnrdupService_UpdateConfig_PublishesConvertedConfig verifies that an
// accepted config reaches the backend with its sources and services
// converted.
func Test_UnrdupService_UpdateConfig_PublishesConvertedConfig(t *testing.T) {
	backend := &fakeBackend{}
	service := unrdup.NewUnrdupService(backend)

	_, err := service.UpdateConfig(t.Context(), &unrduppb.UpdateConfigRequest{
		Name:   "unrdup0",
		Config: validConfig(),
	})
	require.NoError(t, err)

	require.Equal(t, 1, backend.calls)
	require.Len(t, backend.sources, 2)
	require.Len(t, backend.services, 1)

	stored := backend.services[0]
	require.Equal(t, netip.MustParseAddr("192.0.2.1"), stored.VIP)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("10.0.0.10")}, stored.Peers)
	require.Equal(t, []unrdupshm.Endpoint{{Port: 443, Proto: 6, VSIncarnation: [32]byte{3}}}, stored.Endpoints)
}

// Test_UnrdupService_UpdateConfig_OneSourceFamily verifies that a config
// without an IPv6 source publishes a single source.
func Test_UnrdupService_UpdateConfig_OneSourceFamily(t *testing.T) {
	backend := &fakeBackend{}
	service := unrdup.NewUnrdupService(backend)

	config := validConfig()
	config.SourceV6 = nil

	_, err := service.UpdateConfig(t.Context(), &unrduppb.UpdateConfigRequest{
		Name:   "unrdup0",
		Config: config,
	})
	require.NoError(t, err)

	require.Len(t, backend.sources, 1)
}

// Test_UnrdupService_UpdateConfig_NoServices verifies that a config without
// services is accepted and published with an empty service list.
func Test_UnrdupService_UpdateConfig_NoServices(t *testing.T) {
	backend := &fakeBackend{}
	service := unrdup.NewUnrdupService(backend)

	config := validConfig()
	config.Services = nil

	_, err := service.UpdateConfig(t.Context(), &unrduppb.UpdateConfigRequest{
		Name:   "unrdup0",
		Config: config,
	})
	require.NoError(t, err)

	require.Equal(t, 1, backend.calls)
	require.Empty(t, backend.services)
}

// Test_UnrdupService_UpdateConfig_BothTransportsOnOnePort verifies that TCP
// and UDP endpoints may share a port within one service.
func Test_UnrdupService_UpdateConfig_BothTransportsOnOnePort(t *testing.T) {
	backend := &fakeBackend{}
	service := unrdup.NewUnrdupService(backend)

	config := validConfig()
	config.Services[0].Endpoints = append(
		config.Services[0].Endpoints,
		&unrduppb.Endpoint{
			VsIncarnation: identity(4),
			Port:          443,
			Protocol:      unrduppb.Protocol_PROTOCOL_UDP,
		},
	)

	_, err := service.UpdateConfig(t.Context(), &unrduppb.UpdateConfigRequest{
		Name:   "unrdup0",
		Config: config,
	})
	require.NoError(t, err)

	require.Len(t, backend.services[0].Endpoints, 2)
}

// Test_UnrdupService_UpdateConfig_RejectsInvalidConfig verifies that an
// invalid config fails with a flat InvalidArgument status and never reaches
// the backend.
func Test_UnrdupService_UpdateConfig_RejectsInvalidConfig(t *testing.T) {
	cases := []struct {
		name    string
		request *unrduppb.UpdateConfigRequest
	}{
		{
			name: "same vip and port in two services",
			request: withConfig(func(config *unrduppb.Config) {
				second := validConfig().Services[0]
				second.Incarnation = identity(5)
				second.Endpoints[0].Protocol = unrduppb.Protocol_PROTOCOL_UDP
				config.Services = append(config.Services, second)
			}),
		},
		{
			name: "vip unspecified",
			request: withConfig(func(config *unrduppb.Config) {
				config.Services[0].Vip = ipAddr("0.0.0.0")
			}),
		},
		{
			name: "invalid peer also listed as local",
			request: withConfig(func(config *unrduppb.Config) {
				config.Services[0].Peers.Members = []*commonpb.IPAddress{ipAddr("0.1.2.3")}
				config.Services[0].Locals = config.Services[0].Peers
			}),
		},
		{
			name: "peer address unspecified",
			request: withConfig(func(config *unrduppb.Config) {
				config.Services[0].Peers.Members = []*commonpb.IPAddress{
					ipAddr("0.0.0.0"),
				}
			}),
		},
		{
			name: "unusable source for dormant family",
			request: withConfig(func(config *unrduppb.Config) {
				config.SourceV6 = ipv6Net("ff02::1/128")
			}),
		},
		{
			name: "vip of the wrong length",
			request: withConfig(func(config *unrduppb.Config) {
				config.Services[0].Vip = &commonpb.IPAddress{Addr: []byte{1, 2, 3}}
			}),
		},
		{
			name: "source address unspecified",
			request: withConfig(func(config *unrduppb.Config) {
				config.SourceV4 = ipv4Net("0.0.0.0/32")
			}),
		},
		{
			name: "source of the other family mapped into its field",
			request: withConfig(func(config *unrduppb.Config) {
				config.SourceV6 = ipv6Net("::ffff:10.0.0.0/120")
			}),
		},
		{
			name: "source mask scattered",
			request: withConfig(func(config *unrduppb.Config) {
				config.SourceV4 = ipv4Net("10.0.0.1/255.0.255.0")
			}),
		},
		{
			name: "source mask frees the whole address",
			request: withConfig(func(config *unrduppb.Config) {
				config.SourceV4 = ipv4Net("10.0.0.1/0.0.0.0")
			}),
		},
		{
			name: "source mask missing",
			request: withConfig(func(config *unrduppb.Config) {
				config.SourceV4 = &commonpb.IPv4Network{
					Addr: commonpb.NewIPv4Address([4]byte{10, 0, 0, 1}),
				}
			}),
		},
		{
			name: "endpoint served twice",
			request: withConfig(func(config *unrduppb.Config) {
				second := validConfig().Services[0]
				second.Incarnation = identity(6)
				config.Services = append(config.Services, second)
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &fakeBackend{}
			service := unrdup.NewUnrdupService(backend)

			_, err := service.UpdateConfig(t.Context(), tc.request)

			require.Error(t, err)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.NotContains(t, status.Convert(err).Message(), "rpc error", "a status must not nest another")
			require.Zero(t, backend.calls, "nothing may reach shared memory")
		})
	}
}

// withConfig returns an update request carrying the valid test config after
// the given change.
func withConfig(mutate func(config *unrduppb.Config)) *unrduppb.UpdateConfigRequest {
	config := validConfig()
	mutate(config)

	return &unrduppb.UpdateConfigRequest{Name: "unrdup0", Config: config}
}

// Test_UnrdupService_ShowConfig_RendersPublishedConfig verifies that a
// published config converts back to the same sources and services.
func Test_UnrdupService_ShowConfig_RendersPublishedConfig(t *testing.T) {
	backend := &fakeBackend{}
	service := unrdup.NewUnrdupService(backend)

	_, err := service.UpdateConfig(t.Context(), &unrduppb.UpdateConfigRequest{
		Name:   "unrdup0",
		Config: validConfig(),
	})
	require.NoError(t, err)

	response, err := service.ShowConfig(t.Context(), &unrduppb.ShowConfigRequest{
		Name: "unrdup0",
	})
	require.NoError(t, err)

	require.Equal(t, "unrdup0", response.GetName())

	config := response.GetConfig()
	sourceV4, err := config.GetSourceV4().ToNetwork4()
	require.NoError(t, err)
	require.Equal(t, xnetip.MustParseNetwork4("10.0.0.1/32"), sourceV4)
	sourceV6, err := config.GetSourceV6().ToNetwork6()
	require.NoError(t, err)
	require.Equal(t, xnetip.MustParseNetwork6("2001:db8:a::/128"), sourceV6)
	require.Len(t, config.GetServices(), 1)

	stored := config.GetServices()[0]
	require.Equal(t, ipAddr("192.0.2.1").GetAddr(), stored.GetVip().GetAddr())
	require.Len(t, stored.GetPeers().Members, 1)
	require.Equal(t, uint32(443), stored.GetEndpoints()[0].GetPort())
	require.Equal(
		t,
		unrduppb.Protocol_PROTOCOL_TCP,
		stored.GetEndpoints()[0].GetProtocol(),
	)
}

// Test_UnrdupService_ShowConfig_NotFound verifies that showing an unknown
// config reports NotFound.
func Test_UnrdupService_ShowConfig_NotFound(t *testing.T) {
	service := unrdup.NewUnrdupService(&fakeBackend{})

	_, err := service.ShowConfig(t.Context(), &unrduppb.ShowConfigRequest{
		Name: "missing",
	})

	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_UnrdupService_ListConfigs_Empty verifies that a fresh service lists
// no configs.
func Test_UnrdupService_ListConfigs_Empty(t *testing.T) {
	service := unrdup.NewUnrdupService(&fakeBackend{})

	response, err := service.ListConfigs(t.Context(), &unrduppb.ListConfigsRequest{})
	require.NoError(t, err)

	require.Empty(t, response.GetConfigs())
}

// Test_UnrdupService_DeleteConfig_MissingConfig verifies that deleting a
// config that was never created returns NotFound.
func Test_UnrdupService_DeleteConfig_MissingConfig(t *testing.T) {
	service := unrdup.NewUnrdupService(&fakeBackend{})

	response, err := service.DeleteConfig(t.Context(), &unrduppb.DeleteConfigRequest{
		ExpectedRevision: identity(7),
		Name:             "unrdup0",
	})
	require.Nil(t, response)
	require.Equal(t, codes.NotFound, status.Code(err))
}
