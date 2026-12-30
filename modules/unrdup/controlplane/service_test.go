package unrdup_test

import (
	"context"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

func identity(value byte) []byte {
	result := make([]byte, 32)
	result[0] = value
	return result
}

// fakeBackend counts updates and records the sources and services of the
// last published config; it finds nothing to delete in the dataplane.
type fakeBackend struct {
	stored   *unrdupconfig.Config
	calls    int
	sources  []xnetip.Network
	services []unrdupconfig.Service
}

func (m *fakeBackend) Apply(_ context.Context, name string, payload *unrdupconfig.Config, _ []byte) ([]byte, error) {
	if payload == nil {
		return nil, status.Error(codes.NotFound, name)
	}
	m.stored = payload
	m.calls++
	if !payload.SourceV4.Addr().IsUnspecified() {
		m.sources = append(m.sources, xnetip.NetworkFrom4(payload.SourceV4))
	}
	if !payload.SourceV6.Addr().IsUnspecified() {
		m.sources = append(m.sources, xnetip.NetworkFrom6(payload.SourceV6))
	}
	m.services = payload.Services
	return identity(7), nil
}

func (m *fakeBackend) List(context.Context) ([]string, error) { return nil, nil }
func (m *fakeBackend) Show(_ context.Context, name string, configOnly bool) (*unrdupfb.ShowConfigResponseT, error) {
	if m.stored == nil {
		return nil, status.Error(codes.NotFound, name)
	}
	return &unrdupfb.ShowConfigResponseT{Name: name, Config: unrdupfb.ConfigObject(m.stored), Revision: identity(7)}, nil
}

// ipAddr returns the address message for valid address text.
func ipAddr(addr string) *commonfb.IPAddressT {
	return commonfb.NewIPAddressFromAddr(netip.MustParseAddr(addr))
}

// ipv4Net returns the IPv4 network message for valid network text.
func ipv4Net(network string) *commonfb.IPv4NetworkT {
	return commonfb.NewIPv4Network(xnetip.MustParseNetwork4(network))
}

// ipv6Net returns the IPv6 network message for valid network text.
func ipv6Net(network string) *commonfb.IPv6NetworkT {
	return commonfb.NewIPv6Network(xnetip.MustParseNetwork6(network))
}

// validConfig returns a config with both source families and one TCP
// service that the service accepts.
func validConfig() *unrdupfb.ConfigT {
	return &unrdupfb.ConfigT{
		SourceV4: ipv4Net("10.0.0.1/32"),
		SourceV6: ipv6Net("2001:db8:a::/128"),
		Services: []*unrdupfb.ServiceT{
			{
				Vip:    ipAddr("192.0.2.1"),
				Peers:  []*commonfb.IPAddressT{ipAddr("10.0.0.10")},
				Locals: []*commonfb.IPAddressT{}, Ingress: "port0", ModuleIncarnation: identity(2), FanoutRate: 1, FanoutBurst: 2,
				Endpoints: []*unrdupfb.EndpointT{
					{Port: 443, Protocol: unrdupfb.ProtocolPROTOCOL_TCP, VsIncarnation: identity(3)},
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

	_, err := updateConfig(service, t.Context(), &unrdupfb.UpdateConfigRequestT{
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
	require.Equal(t, []unrdupconfig.Endpoint{{Port: 443, Proto: 6, VSIncarnation: [32]byte{3}}}, stored.Endpoints)
}

// Test_UnrdupService_UpdateConfig_OneSourceFamily verifies that a config
// without an IPv6 source publishes a single source.
func Test_UnrdupService_UpdateConfig_OneSourceFamily(t *testing.T) {
	backend := &fakeBackend{}
	service := unrdup.NewUnrdupService(backend)

	config := validConfig()
	config.SourceV6 = nil

	_, err := updateConfig(service, t.Context(), &unrdupfb.UpdateConfigRequestT{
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

	_, err := updateConfig(service, t.Context(), &unrdupfb.UpdateConfigRequestT{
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
		&unrdupfb.EndpointT{
			VsIncarnation: identity(4),
			Port:          443,
			Protocol:      unrdupfb.ProtocolPROTOCOL_UDP,
		},
	)

	_, err := updateConfig(service, t.Context(), &unrdupfb.UpdateConfigRequestT{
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
		request *unrdupfb.UpdateConfigRequestT
	}{
		{
			name: "same vip and port in two services",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				second := validConfig().Services[0]

				second.Endpoints[0].Protocol = unrdupfb.ProtocolPROTOCOL_UDP
				config.Services = append(config.Services, second)
			}),
		},
		{
			name: "vip unspecified",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				config.Services[0].Vip = ipAddr("0.0.0.0")
			}),
		},
		{
			name: "invalid peer also listed as local",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				config.Services[0].Peers = []*commonfb.IPAddressT{ipAddr("0.1.2.3")}
				config.Services[0].Locals = config.Services[0].Peers
			}),
		},
		{
			name: "peer address unspecified",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				config.Services[0].Peers = []*commonfb.IPAddressT{
					ipAddr("0.0.0.0"),
				}
			}),
		},
		{
			name: "unusable source for dormant family",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				config.SourceV6 = ipv6Net("ff02::1/128")
			}),
		},
		{
			name: "vip of the wrong length",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				config.Services[0].Vip = &commonfb.IPAddressT{Addr: []byte{1, 2, 3}}
			}),
		},
		{
			name: "source address unspecified",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				config.SourceV4 = ipv4Net("0.0.0.0/32")
			}),
		},
		{
			name: "source of the other family mapped into its field",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				config.SourceV6 = ipv6Net("::ffff:10.0.0.0/120")
			}),
		},
		{
			name: "source mask scattered",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				config.SourceV4 = ipv4Net("10.0.0.1/255.0.255.0")
			}),
		},
		{
			name: "source mask frees the whole address",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				config.SourceV4 = ipv4Net("10.0.0.1/0.0.0.0")
			}),
		},
		{
			name: "zero source mask",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				config.SourceV4 = &commonfb.IPv4NetworkT{
					Addr: commonfb.NewIPv4Address([4]byte{10, 0, 0, 1}),
					Mask: &commonfb.IPv4AddressT{},
				}
			}),
		},
		{
			name: "endpoint served twice",
			request: withConfig(func(config *unrdupfb.ConfigT) {
				second := validConfig().Services[0]

				config.Services = append(config.Services, second)
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &fakeBackend{}
			service := unrdup.NewUnrdupService(backend)

			_, err := updateConfig(service, t.Context(), tc.request)

			require.Error(t, err)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.NotContains(t, status.Convert(err).Message(), "rpc error", "a status must not nest another")
			require.Zero(t, backend.calls, "nothing may reach shared memory")
		})
	}
}

// withConfig returns an update request carrying the valid test config after
// the given change.
func withConfig(mutate func(config *unrdupfb.ConfigT)) *unrdupfb.UpdateConfigRequestT {
	config := validConfig()
	mutate(config)

	return &unrdupfb.UpdateConfigRequestT{Name: "unrdup0", Config: config}
}

// Test_UnrdupService_ShowConfig_RendersPublishedConfig verifies that a
// published config converts back to the same sources and services.
func Test_UnrdupService_ShowConfig_RendersPublishedConfig(t *testing.T) {
	backend := &fakeBackend{}
	service := unrdup.NewUnrdupService(backend)

	_, err := updateConfig(service, t.Context(), &unrdupfb.UpdateConfigRequestT{
		Name:   "unrdup0",
		Config: validConfig(),
	})
	require.NoError(t, err)

	response, err := showConfig(service, t.Context(), &unrdupfb.ShowConfigRequestT{
		Name: "unrdup0",
	})
	require.NoError(t, err)

	require.Equal(t, "unrdup0", response.Name)

	config := response.Config
	require.Equal(t, validConfig(), config)
	require.Len(t, config.Services, 1)

	stored := config.Services[0]
	require.Equal(t, ipAddr("192.0.2.1").Addr, stored.Vip.Addr)
	require.Len(t, stored.Peers, 1)
	require.Equal(t, uint32(443), stored.Endpoints[0].Port)
	require.Equal(
		t,
		unrdupfb.ProtocolPROTOCOL_TCP,
		stored.Endpoints[0].Protocol,
	)
}

// Test_UnrdupService_ShowConfig_NotFound verifies that showing an unknown
// config reports NotFound.
func Test_UnrdupService_ShowConfig_NotFound(t *testing.T) {
	service := unrdup.NewUnrdupService(&fakeBackend{})

	_, err := showConfig(service, t.Context(), &unrdupfb.ShowConfigRequestT{
		Name: "missing",
	})

	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_UnrdupService_ListConfigs_Empty verifies that a fresh service lists
// no configs.
func Test_UnrdupService_ListConfigs_Empty(t *testing.T) {
	service := unrdup.NewUnrdupService(&fakeBackend{})

	response, err := listConfigs(service, t.Context())
	require.NoError(t, err)

	require.Empty(t, response.Configs)
}

// Test_UnrdupService_DeleteConfig_MissingConfig verifies that deleting a
// config that was never created returns NotFound.
func Test_UnrdupService_DeleteConfig_MissingConfig(t *testing.T) {
	service := unrdup.NewUnrdupService(&fakeBackend{})

	response, err := deleteConfig(service, t.Context(), &unrdupfb.DeleteConfigRequestT{
		ExpectedRevision: identity(7),
		Name:             "unrdup0",
	})
	require.Nil(t, response)
	require.Equal(t, codes.NotFound, status.Code(err))
}

func updateConfig(service *unrdup.UnrdupService, ctx context.Context, request *unrdupfb.UpdateConfigRequestT) (*unrdupfb.UpdateConfigResponseT, error) {
	reply, err := service.UpdateConfig(ctx, fbtest.Receive(unrdupfb.NewUpdateConfigRequest(request.Name, request.Config, request.ExpectedRevision)))
	if err != nil {
		return nil, err
	}
	return fbtest.Receive(reply).UnPack(), nil
}

func deleteConfig(service *unrdup.UnrdupService, ctx context.Context, request *unrdupfb.DeleteConfigRequestT) (*unrdupfb.DeleteConfigResponseT, error) {
	reply, err := service.DeleteConfig(ctx, fbtest.Receive(unrdupfb.NewDeleteConfigRequest(request.Name, request.ExpectedRevision)))
	if err != nil {
		return nil, err
	}
	return fbtest.Receive(reply).UnPack(), nil
}

func listConfigs(service *unrdup.UnrdupService, ctx context.Context) (*unrdupfb.ListConfigsResponseT, error) {
	reply, err := service.ListConfigs(ctx, fbtest.Receive(unrdupfb.NewListConfigsRequest()))
	if err != nil {
		return nil, err
	}
	return fbtest.Receive(reply).UnPack(), nil
}

func showConfig(service *unrdup.UnrdupService, ctx context.Context, request *unrdupfb.ShowConfigRequestT) (*unrdupfb.ShowConfigResponseT, error) {
	reply, err := service.ShowConfig(ctx, fbtest.Receive(unrdupfb.NewShowConfigRequest(request.Name, request.ConfigOnly)))
	if err != nil {
		return nil, err
	}
	return fbtest.Receive(reply).UnPack(), nil
}
