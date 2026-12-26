package dscp_test

import (
	"context"
	"net/netip"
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
	dscp "github.com/yanet-platform/yanet2/modules/dscp/controlplane"
	dscpfb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpfb/v1"
)

// prefixes parses valid CIDR test inputs.
func prefixes(networks ...string) []netip.Prefix {
	result := make([]netip.Prefix, len(networks))
	for idx, network := range networks {
		result[idx] = netip.MustParsePrefix(network)
	}
	return result
}

// mockModuleHandle is a shared-memory handle whose release always succeeds.
type mockModuleHandle struct{}

func (m mockModuleHandle) Free() error {
	return nil
}

// mockBackend counts publications and finds nothing to delete.
type mockBackend struct {
	Updates int
}

func (m *mockBackend) Update(name string, payload *dscpfb.Settings) (crud.Handle, error) {
	m.Updates++
	return mockModuleHandle{}, nil
}

func (m *mockBackend) Delete(name string) error {
	return cpconfig.ErrNotFound
}

// updateRequest prepares a received update with a complete configuration.
func updateRequest(t *testing.T, settings dscpfb.Settings) *dscpfb.UpdateConfigRequest {
	t.Helper()
	request, err := dscpfb.NewUpdateConfigRequest("mark", settings)
	require.NoError(t, err)
	return fbtest.Receive(request)
}

// updateConfig applies the same validation as the gateway before publication.
func updateConfig(t *testing.T, service *dscp.DscpService, request *dscpfb.UpdateConfigRequest) error {
	t.Helper()
	_, err := xgrpc.ValidateUnaryInterceptor()(
		t.Context(),
		request,
		&grpc.UnaryServerInfo{},
		func(ctx context.Context, message any) (any, error) {
			return service.UpdateConfig(ctx, message.(*dscpfb.UpdateConfigRequest))
		},
	)
	return err
}

// showConfig reads the complete published configuration with its marking.
func showConfig(t *testing.T, service *dscp.DscpService) dscpfb.Settings {
	t.Helper()
	response, err := service.ShowConfig(t.Context(), fbtest.Receive(dscpfb.NewShowConfigRequest("mark")))
	require.NoError(t, err)
	config := fbtest.Receive(response).Config(nil)
	require.NotNil(t, config)
	require.NotNil(t, config.DscpConfig(nil))
	settings, err := dscpfb.ReadConfig(config)
	require.NoError(t, err)
	return settings
}

// Test_DscpService_UpdateAndShow verifies that masking precedes sorting
// and deduplication in each direction and address family.
func Test_DscpService_UpdateAndShow(t *testing.T) {
	service := dscp.NewDscpService(&mockBackend{})
	request := updateRequest(t, dscpfb.Settings{
		SourcePrefixes4:      prefixes("192.0.2.0/24", "10.0.0.0/24", "10.0.0.0/8", "10.0.0.0/24"),
		SourcePrefixes6:      prefixes("2001:db8:4::/48", "2001:db8:3::/48", "2001:db8:4::/48"),
		DestinationPrefixes4: prefixes("192.168.0.0/16", "10.0.1.0/24", "192.168.0.0/16"),
		DestinationPrefixes6: prefixes("2001:db8::/32", "::ffff:192.0.2.0/120", "2001:db8::/32"),
		Flag:                 1, Mark: 46,
	})
	config := request.Config(nil)
	var network4 commonfb.IPv4Prefix
	require.True(t, config.SourcePrefixes4(&network4, 1))
	require.True(t, network4.Addr(nil).MutateAddr(0x0a000001))
	var network6 commonfb.IPv6Prefix
	require.True(t, config.DestinationPrefixes6(&network6, 0))
	require.True(t, network6.Addr(nil).MutateLo(1))

	require.NoError(t, updateConfig(t, service, request))
	require.Equal(t, dscpfb.Settings{
		SourcePrefixes4:      prefixes("10.0.0.0/8", "10.0.0.0/24", "192.0.2.0/24"),
		SourcePrefixes6:      prefixes("2001:db8:3::/48", "2001:db8:4::/48"),
		DestinationPrefixes4: prefixes("10.0.1.0/24", "192.168.0.0/16"),
		DestinationPrefixes6: prefixes("::ffff:192.0.2.0/120", "2001:db8::/32"),
		Flag:                 1, Mark: 46,
	}, showConfig(t, service))
}

// Test_DscpService_UpdateReplacesWholeConfig verifies that omitted
// directions and marking settings clear earlier values on every update.
func Test_DscpService_UpdateReplacesWholeConfig(t *testing.T) {
	service := dscp.NewDscpService(&mockBackend{})
	require.NoError(t, updateConfig(t, service, updateRequest(t, dscpfb.Settings{
		DestinationPrefixes4: prefixes("10.0.0.0/8"),
		DestinationPrefixes6: prefixes("2001:db8::/32"),
		Flag:                 1, Mark: 8,
	})))
	request := updateRequest(t, dscpfb.Settings{
		SourcePrefixes4: prefixes("192.0.2.0/24"),
		SourcePrefixes6: prefixes("2001:db8:1::/48"),
		Flag:            2, Mark: 46,
	})
	for range 2 {
		require.NoError(t, updateConfig(t, service, request))
		settings := showConfig(t, service)
		require.Equal(t, prefixes("192.0.2.0/24"), settings.SourcePrefixes4)
		require.Equal(t, prefixes("2001:db8:1::/48"), settings.SourcePrefixes6)
		require.Empty(t, settings.DestinationPrefixes4)
		require.Empty(t, settings.DestinationPrefixes6)
		require.Equal(t, uint32(2), settings.Flag)
		require.Equal(t, uint32(46), settings.Mark)
	}

	builder := flatbuffers.NewBuilder(64)
	empty := dscpfb.UpdateConfigRequestT{Name: "mark", Config: &dscpfb.ConfigT{}}
	builder.Finish(empty.Pack(builder))
	require.NoError(t, updateConfig(t, service, fbtest.Receive(xgrpc.TakeFlatBuffer[dscpfb.UpdateConfigRequest](builder))))
	settings := showConfig(t, service)
	require.Empty(t, settings.SourcePrefixes4)
	require.Empty(t, settings.SourcePrefixes6)
	require.Zero(t, settings.Flag)
	require.Zero(t, settings.Mark)
	list, err := service.ListConfigs(t.Context(), fbtest.Receive(dscpfb.NewListConfigsRequest()))
	require.NoError(t, err)
	names := fbtest.Receive(list)
	require.Equal(t, 1, names.ConfigsLength())
	require.Equal(t, "mark", string(names.Configs(0)))
}

// Test_DscpService_InvalidKeepsPreviousConfig verifies that a bad prefix
// or marking never reaches the backend and leaves the published config intact.
func Test_DscpService_InvalidKeepsPreviousConfig(t *testing.T) {
	backend := &mockBackend{}
	service := dscp.NewDscpService(backend)
	require.NoError(t, updateConfig(t, service, updateRequest(t, dscpfb.Settings{
		DestinationPrefixes4: prefixes("192.0.2.0/24"), Flag: 2, Mark: 46,
	})))
	before := showConfig(t, service)
	for _, tc := range []struct {
		name   string
		config *dscpfb.ConfigT
	}{
		{"no configuration", nil},
		{"invalid mode", &dscpfb.ConfigT{DscpConfig: &dscpfb.DscpConfigT{Flag: 256}}},
		{"invalid mark", &dscpfb.ConfigT{DscpConfig: &dscpfb.DscpConfigT{Mark: 64}}},
		{"IPv4 source longer than 32", &dscpfb.ConfigT{
			SourcePrefixes4: []*commonfb.IPv4PrefixT{{Addr: &commonfb.IPv4AddressT{}, PrefixLen: 33}},
		}},
		{"IPv6 source longer than 128", &dscpfb.ConfigT{
			SourcePrefixes6: []*commonfb.IPv6PrefixT{{Addr: &commonfb.IPv6AddressT{}, PrefixLen: 129}},
		}},
		{"IPv4 destination length overflows a byte", &dscpfb.ConfigT{
			DestinationPrefixes4: []*commonfb.IPv4PrefixT{{Addr: &commonfb.IPv4AddressT{}, PrefixLen: 256}},
		}},
		{"invalid IPv6 destination beside a valid IPv4 destination", &dscpfb.ConfigT{
			DestinationPrefixes4: []*commonfb.IPv4PrefixT{{Addr: &commonfb.IPv4AddressT{}, PrefixLen: 24}},
			DestinationPrefixes6: []*commonfb.IPv6PrefixT{{Addr: &commonfb.IPv6AddressT{}, PrefixLen: 129}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(128)
			request := dscpfb.UpdateConfigRequestT{Name: "mark", Config: tc.config}
			builder.Finish(request.Pack(builder))
			err := updateConfig(t, service, fbtest.Receive(xgrpc.TakeFlatBuffer[dscpfb.UpdateConfigRequest](builder)))
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.Equal(t, 1, backend.Updates)
			require.Equal(t, before, showConfig(t, service))
		})
	}
}

// Test_DscpService_MissingConfig verifies that reading and deleting an
// unknown configuration both report NotFound.
func Test_DscpService_MissingConfig(t *testing.T) {
	service := dscp.NewDscpService(&mockBackend{})
	_, err := service.ShowConfig(t.Context(), fbtest.Receive(dscpfb.NewShowConfigRequest("mark")))
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = service.DeleteConfig(t.Context(), fbtest.Receive(dscpfb.NewDeleteConfigRequest("mark")))
	require.Equal(t, codes.NotFound, status.Code(err))
}
