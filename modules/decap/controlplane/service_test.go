package decap

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	decapfb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decapfb/v1"
)

// prefixes parses valid CIDR test inputs.
func prefixes(networks ...string) []netip.Prefix {
	result := make([]netip.Prefix, len(networks))
	for idx, network := range networks {
		result[idx] = netip.MustParsePrefix(network)
	}
	return result
}

// updateRequest creates a verified request for the test configuration.
func updateRequest(t *testing.T, prefixes4, prefixes6 []netip.Prefix) *decapfb.UpdateConfigRequest {
	t.Helper()
	request, err := decapfb.NewUpdateConfigRequest("decap0", prefixes4, prefixes6)
	require.NoError(t, err)
	return fbtest.Receive(request)
}

// mockModuleHandle is a shared-memory handle whose release always succeeds.
type mockModuleHandle struct{}

func (m *mockModuleHandle) Free() error {
	return nil
}

// mockBackend publishes every config, hands out a fresh handle and finds
// nothing to delete in the dataplane.
type mockBackend struct{}

func (m *mockBackend) Update(name string, payload PrefixSets) (crud.Handle, error) {
	return &mockModuleHandle{}, nil
}

func (m *mockBackend) Delete(name string) error {
	return cpconfig.ErrNotFound
}

// newTestService starts with an empty store and a successful publisher.
func newTestService(t *testing.T) *DecapService {
	t.Helper()
	return NewDecapService(&mockBackend{})
}

// Test_DecapService_UpdateAndShow verifies that the service masks host
// bits before sorting and deduplicating each family independently.
func Test_DecapService_UpdateAndShow(t *testing.T) {
	service := newTestService(t)
	request := updateRequest(t,
		prefixes("192.0.2.0/24", "10.0.0.0/24", "10.0.0.0/8", "10.0.0.0/24"),
		prefixes("2001:db8::/32", "::ffff:192.0.2.0/120", "2001:db8::/32"),
	)
	var network4 commonfb.IPv4Prefix
	require.True(t, request.Prefixes4(&network4, 1))
	require.True(t, network4.Addr(nil).MutateAddr(0x0a000001))
	var network6 commonfb.IPv6Prefix
	require.True(t, request.Prefixes6(&network6, 0))
	require.True(t, network6.Addr(nil).MutateLo(1))

	response, err := service.UpdateConfig(t.Context(), request)
	require.NoError(t, err)
	require.NotNil(t, fbtest.Receive(response))

	show, err := service.ShowConfig(t.Context(), fbtest.Receive(decapfb.NewShowConfigRequest("decap0")))
	require.NoError(t, err)
	result := fbtest.Receive(show)
	require.True(t, result.Prefixes4(&network4, 1))
	require.Equal(t, uint32(0x0a000000), network4.Addr(nil).Addr())
	require.Equal(t, uint32(24), network4.PrefixLen())
	prefixes4, prefixes6, err := decapfb.ReadPrefixes(result)
	require.NoError(t, err)
	require.Equal(t, prefixes("10.0.0.0/8", "10.0.0.0/24", "192.0.2.0/24"), prefixes4)
	require.Equal(t, prefixes("::ffff:192.0.2.0/120", "2001:db8::/32"), prefixes6)
}

// Test_DecapService_UpdateFullyReplaces verifies that an omitted family
// clears the previous set and the other family loses its old prefixes.
func Test_DecapService_UpdateFullyReplaces(t *testing.T) {
	service := newTestService(t)
	_, err := service.UpdateConfig(t.Context(), updateRequest(t,
		prefixes("10.0.0.0/24", "10.0.1.0/24"), prefixes("2001:db8::/32"),
	))
	require.NoError(t, err)

	_, err = service.UpdateConfig(t.Context(), updateRequest(t, prefixes("192.168.0.0/16"), nil))
	require.NoError(t, err)
	show, err := service.ShowConfig(t.Context(), fbtest.Receive(decapfb.NewShowConfigRequest("decap0")))
	require.NoError(t, err)
	prefixes4, prefixes6, err := decapfb.ReadPrefixes(fbtest.Receive(show))
	require.NoError(t, err)
	require.Equal(t, prefixes("192.168.0.0/16"), prefixes4)
	require.Empty(t, prefixes6)
}

// Test_DecapService_ListUpdateList verifies that an empty prefix set still
// creates a named configuration.
func Test_DecapService_ListUpdateList(t *testing.T) {
	service := newTestService(t)
	ctx := t.Context()
	request := fbtest.Receive(decapfb.NewListConfigsRequest())
	list, err := service.ListConfigs(ctx, request)
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(list).ConfigsLength())

	_, err = service.UpdateConfig(ctx, updateRequest(t, nil, nil))
	require.NoError(t, err)
	list, err = service.ListConfigs(ctx, request)
	require.NoError(t, err)
	response := fbtest.Receive(list)
	require.Equal(t, 1, response.ConfigsLength())
	require.Equal(t, "decap0", string(response.Configs(0)))
}

// Test_DecapService_InvalidPrefix verifies that out-of-range lengths are
// rejected before publication, including values that overflow a byte.
func Test_DecapService_InvalidPrefix(t *testing.T) {
	for _, tc := range []struct {
		name             string
		length4, length6 uint32
	}{
		{"IPv4 prefix length exceeds 32", 33, 128},
		{"IPv6 prefix length exceeds 128", 32, 129},
		{"IPv4 prefix length overflows a byte", 256, 128},
		{"IPv6 prefix length overflows a byte", 32, 256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := newTestService(t)
			request := updateRequest(t, prefixes("0.0.0.0/0"), prefixes("::/0"))
			var network4 commonfb.IPv4Prefix
			require.True(t, request.Prefixes4(&network4, 0))
			require.True(t, network4.MutatePrefixLen(tc.length4))
			var network6 commonfb.IPv6Prefix
			require.True(t, request.Prefixes6(&network6, 0))
			require.True(t, network6.MutatePrefixLen(tc.length6))
			require.NoError(t, request.Validate())

			response, err := service.UpdateConfig(t.Context(), request)
			require.Nil(t, response)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			list, err := service.ListConfigs(t.Context(), fbtest.Receive(decapfb.NewListConfigsRequest()))
			require.NoError(t, err)
			require.Zero(t, fbtest.Receive(list).ConfigsLength())
		})
	}
}

// Test_DecapService_DeleteConfig_MissingConfig verifies that deleting a
// config that was never created returns NotFound.
func Test_DecapService_DeleteConfig_MissingConfig(t *testing.T) {
	service := newTestService(t)
	response, err := service.DeleteConfig(t.Context(), fbtest.Receive(decapfb.NewDeleteConfigRequest("decap0")))
	require.Nil(t, response)
	require.Equal(t, codes.NotFound, status.Code(err))
}
