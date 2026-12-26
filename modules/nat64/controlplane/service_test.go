package nat64_test

import (
	"cmp"
	"context"
	"math"
	"net/netip"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	nat64 "github.com/yanet-platform/yanet2/modules/nat64/controlplane"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64config"
	nat64fb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64fb/v1"
)

// mockHandle is a shared-memory handle whose release always succeeds.
type mockHandle struct{}

func (m *mockHandle) Free() error {
	return nil
}

// mockBackend records publications and finds nothing to delete.
type mockBackend struct {
	configs []nat64config.Config
}

func (m *mockBackend) Update(name string, config *nat64config.Config) (crud.Handle, error) {
	m.configs = append(m.configs, *config)
	return &mockHandle{}, nil
}

func (m *mockBackend) Delete(name string) error {
	return cpconfig.ErrNotFound
}

// wirePrefix preserves host bits so the service must mask them itself.
func wirePrefix(value string) *commonfb.IPv6PrefixT {
	prefix := netip.MustParsePrefix(value)
	return &commonfb.IPv6PrefixT{
		Addr:      commonfb.NewIPv6Address(prefix.Addr().As16()),
		PrefixLen: uint32(prefix.Bits()),
	}
}

// wireMapping builds an address pair with the supplied prefix index.
func wireMapping(ipv4, ipv6 string, prefixIndex uint32) *nat64fb.MappingT {
	return &nat64fb.MappingT{
		Ipv4:        commonfb.NewIPv4Address(netip.MustParseAddr(ipv4).As4()),
		Ipv6:        commonfb.NewIPv6Address(netip.MustParseAddr(ipv6).As16()),
		PrefixIndex: prefixIndex,
	}
}

// updateRequest allows omitted fields and out-of-range values on the wire.
func updateRequest(name string, config *nat64fb.ConfigT) *nat64fb.UpdateConfigRequest {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&nat64fb.UpdateConfigRequestT{Name: name, Config: config}).Pack(builder))
	return nat64fb.GetRootAsUpdateConfigRequest(builder.FinishedBytes(), 0)
}

// updateConfig applies request validation before dispatch, as gRPC does.
func updateConfig(t *testing.T, service *nat64.NAT64Service, config *nat64fb.ConfigT) error {
	t.Helper()
	_, err := xgrpc.ValidateUnaryInterceptor()(
		t.Context(),
		updateRequest("nat64-0", config),
		&grpc.UnaryServerInfo{},
		func(ctx context.Context, message any) (any, error) {
			return service.UpdateConfig(ctx, message.(*nat64fb.UpdateConfigRequest))
		},
	)
	return err
}

// showConfig reads the service's published configuration through the codec.
func showConfig(t *testing.T, service *nat64.NAT64Service) *nat64fb.ConfigT {
	t.Helper()
	response, err := service.ShowConfig(t.Context(), fbtest.Receive(nat64fb.NewShowConfigRequest("nat64-0")))
	require.NoError(t, err)
	return fbtest.Receive(response).Config(nil).UnPack()
}

// Test_NAT64Service_MissingConfig verifies that both reads and deletes of
// an unknown name return NotFound.
func Test_NAT64Service_MissingConfig(t *testing.T) {
	service := nat64.NewNAT64Service(&mockBackend{})
	_, err := service.ShowConfig(t.Context(), fbtest.Receive(nat64fb.NewShowConfigRequest("missing")))
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = service.DeleteConfig(t.Context(), fbtest.Receive(nat64fb.NewDeleteConfigRequest("missing")))
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_NAT64Service_UpdateConfig_ReplacesWholeConfig verifies that every
// update starts from defaults and an explicitly present MTU can be zero.
func Test_NAT64Service_UpdateConfig_ReplacesWholeConfig(t *testing.T) {
	previous := &nat64fb.ConfigT{
		Prefixes: []*commonfb.IPv6PrefixT{wirePrefix("64:ff9b::/96"), wirePrefix("2001:db8::/96")},
		Mappings: []*nat64fb.MappingT{
			wireMapping("192.0.2.1", "2001:db8::1", 0),
			wireMapping("192.0.2.2", "2001:db8::2", 1),
		},
		Mtu:                &nat64fb.MTUConfigT{Ipv4Mtu: 1500, Ipv6Mtu: 1500},
		DropUnknownMapping: true,
	}
	for _, tc := range []struct {
		name string
		mtu  *nat64fb.MTUConfigT
		want nat64fb.MTUConfigT
	}{
		{name: "omitted MTU restores defaults", want: nat64fb.MTUConfigT{Ipv4Mtu: 1450, Ipv6Mtu: 1280}},
		{name: "explicit zeroes survive", mtu: &nat64fb.MTUConfigT{}},
		{
			name: "one explicit MTU leaves the other at zero",
			mtu:  &nat64fb.MTUConfigT{Ipv6Mtu: 1300},
			want: nat64fb.MTUConfigT{Ipv6Mtu: 1300},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := nat64.NewNAT64Service(&mockBackend{})
			require.NoError(t, updateConfig(t, service, previous))
			require.Equal(t, previous, showConfig(t, service))
			require.NoError(t, updateConfig(t, service, &nat64fb.ConfigT{Mtu: tc.mtu}))
			got := showConfig(t, service)
			require.Empty(t, got.Prefixes)
			require.Empty(t, got.Mappings)
			require.False(t, got.DropUnknownMapping)
			require.Equal(t, &tc.want, got.Mtu)
		})
	}
}

// Test_NAT64Service_Order verifies that host bits are cleared without
// changing indices or the precedence of mappings with the same IPv6 address.
func Test_NAT64Service_Order(t *testing.T) {
	backend := &mockBackend{}
	service := nat64.NewNAT64Service(backend)
	config := &nat64fb.ConfigT{
		Prefixes: []*commonfb.IPv6PrefixT{wirePrefix("2001:db8:1::a/96"), wirePrefix("::ffff:192.0.2.1/96")},
		Mappings: []*nat64fb.MappingT{
			wireMapping("192.0.2.3", "2001:db8:1::3", 1),
			wireMapping("192.0.2.1", "2001:db8:1::3", 0),
			wireMapping("0.0.0.0", "::", 0),
		},
		Mtu:               &nat64fb.MTUConfigT{Ipv4Mtu: 1400, Ipv6Mtu: 1300},
		DropUnknownPrefix: true,
	}
	require.NoError(t, updateConfig(t, service, config))
	require.Len(t, backend.configs, 1)
	require.Equal(t, [][12]byte{{0x20, 1, 0x0d, 0xb8, 0, 1}, {10: 0xff, 11: 0xff}}, backend.configs[0].Prefixes)
	require.Equal(t, uint32(1), backend.configs[0].Mappings[0].PrefixIndex)
	require.Equal(t, netip.MustParseAddr("192.0.2.1"), backend.configs[0].Mappings[1].IPv4)
	config.Prefixes = []*commonfb.IPv6PrefixT{wirePrefix("2001:db8:1::/96"), wirePrefix("::ffff:0:0/96")}
	require.Equal(t, config, showConfig(t, service))

	list, err := service.ListConfigs(t.Context(), fbtest.Receive(nat64fb.NewListConfigsRequest()))
	require.NoError(t, err)
	require.Equal(t, []string{"nat64-0"}, fbtest.Receive(list).UnPack().Configs)
}

// Test_NAT64Service_UpdateConfig_InvalidKeepsPreviousConfig verifies that
// invalid input never reaches publication or changes the current config.
func Test_NAT64Service_UpdateConfig_InvalidKeepsPreviousConfig(t *testing.T) {
	prefixes := []*commonfb.IPv6PrefixT{wirePrefix("64:ff9b::/96")}
	mapping := wireMapping("192.0.2.3", "2001:db8::3", 0)
	for _, tc := range []struct {
		name   string
		config *nat64fb.ConfigT
		field  string
	}{
		{"missing config", nil, "config is required"},
		{"prefix shorter than /96", &nat64fb.ConfigT{Prefixes: []*commonfb.IPv6PrefixT{wirePrefix("2001:db8::/64")}}, "prefixes[0]"},
		{"prefix longer than /96", &nat64fb.ConfigT{Prefixes: []*commonfb.IPv6PrefixT{wirePrefix("2001:db8::/97")}}, "prefixes[0]"},
		{"duplicate after masking", &nat64fb.ConfigT{
			Prefixes: []*commonfb.IPv6PrefixT{wirePrefix("64:ff9b::1/96"), wirePrefix("64:ff9b::2/96")},
		}, "prefixes[1]"},
		{"IPv4-mapped host", &nat64fb.ConfigT{
			Prefixes: prefixes, Mappings: []*nat64fb.MappingT{wireMapping("192.0.2.3", "::ffff:192.0.2.3", 0)},
		}, "mappings[0]"},
		{"no prefixes", &nat64fb.ConfigT{Mappings: []*nat64fb.MappingT{mapping}}, "mappings[0]"},
		{"index equals prefix count", &nat64fb.ConfigT{
			Prefixes: prefixes, Mappings: []*nat64fb.MappingT{wireMapping("192.0.2.3", "2001:db8::3", 1)},
		}, "mappings[0]"},
		{"largest prefix index", &nat64fb.ConfigT{
			Prefixes: prefixes, Mappings: []*nat64fb.MappingT{wireMapping("192.0.2.3", "2001:db8::3", math.MaxUint32)},
		}, "mappings[0]"},
		{"IPv4 address mapped twice", &nat64fb.ConfigT{
			Prefixes: prefixes, Mappings: []*nat64fb.MappingT{mapping, wireMapping("192.0.2.3", "2001:db8::4", 0)},
		}, "mappings[1]"},
		{"MTU out of range", &nat64fb.ConfigT{Mtu: &nat64fb.MTUConfigT{Ipv4Mtu: 65536}}, "ipv4_mtu"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &mockBackend{}
			service := nat64.NewNAT64Service(backend)
			require.NoError(t, updateConfig(t, service, &nat64fb.ConfigT{
				Prefixes: prefixes, Mappings: []*nat64fb.MappingT{mapping},
			}))
			before := showConfig(t, service)
			err := updateConfig(t, service, tc.config)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.ErrorContains(t, err, tc.field)
			require.Len(t, backend.configs, 1)
			require.Equal(t, before, showConfig(t, service))
		})
	}
}

// Test_NAT64_RefusesInvalidUpdates verifies that even a direct call past
// the interceptor refuses invalid native values without allocating memory.
func Test_NAT64_RefusesInvalidUpdates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		mtu    *nat64fb.MTUConfigT
	}{
		{name: "module name without room for its terminator", config: strings.Repeat("n", len(layout.CpModule{}.Name))},
		{name: "IPv4 MTU above its field", mtu: &nat64fb.MTUConfigT{Ipv4Mtu: nat64fb.MaxMTU + 1, Ipv6Mtu: 1280}},
		{name: "IPv6 MTU above its field", mtu: &nat64fb.MTUConfigT{Ipv4Mtu: 1450, Ipv6Mtu: nat64fb.MaxMTU + 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := nativetest.NewModuleAgent("nat64", 8<<20)
			service := nat64.NewNAT64Service(nat64.NewBackend(agent))
			free := agent.FreeSize()
			config := &nat64fb.ConfigT{
				Prefixes: []*commonfb.IPv6PrefixT{wirePrefix("2001:db8::/96")},
				Mappings: []*nat64fb.MappingT{wireMapping("192.0.2.10", "2001:db8::10", 0)},
				Mtu:      tc.mtu,
			}
			_, err := service.UpdateConfig(t.Context(), updateRequest(cmp.Or(tc.config, "nat64-test"), config))
			require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
			require.Equal(t, free, agent.FreeSize(), "the agent's free bytes")
		})
	}
}
