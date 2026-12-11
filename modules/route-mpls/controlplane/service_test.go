package route_mpls

import (
	"errors"
	"math"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/maptrie"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	routemplspb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
)

var errInjectedBackend = errors.New("injected backend failure")

type mockModuleHandle struct{}

func (m *mockModuleHandle) Free() error {
	return nil
}

// mockBackend publishes every config and finds nothing to delete in the
// dataplane.
type mockBackend struct{}

func (m *mockBackend) Update(name string, payload *routeMPLSConfig) (crud.Handle, error) {
	return &mockModuleHandle{}, nil
}

func (m *mockBackend) Delete(name string) error {
	return cpconfig.ErrNotFound
}

// flakyBackend publishes the first config and fails every later update.
type flakyBackend struct {
	numCalls atomic.Int64
}

func (m *flakyBackend) Update(name string, payload *routeMPLSConfig) (crud.Handle, error) {
	if m.numCalls.Add(1) >= 2 {
		return nil, errInjectedBackend
	}
	return &mockModuleHandle{}, nil
}

func (m *flakyBackend) Delete(name string) error {
	return nil
}

func newTestService(t *testing.T) *RouteMPLSService {
	t.Helper()
	return NewRouteMPLSService(&mockBackend{})
}

// makeRule builds a proto Rule for use in test requests.
func makeRule(t *testing.T, cidr string, dst string, label uint32) *routemplspb.Rule {
	t.Helper()

	prefix, err := commonpb.NewIPPrefixFromPrefix(netip.MustParsePrefix(cidr))
	require.NoError(t, err)

	return &routemplspb.Rule{
		Prefix: prefix,
		Nexthop: &routemplspb.NextHop{
			Label:         label,
			SourceIp:      commonpb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
			DestinationIp: commonpb.NewIPAddressFromAddr(netip.MustParseAddr(dst)),
			Weight:        1,
			Counter:       "test-counter",
		},
	}
}

func Test_RouteMPLSService_CreateConfig_HappyPath(t *testing.T) {
	svc := newTestService(t)

	resp, err := svc.CreateConfig(t.Context(), &routemplspb.CreateConfigRequest{
		Name:  "mpls0",
		Rules: []*routemplspb.Rule{makeRule(t, "10.0.0.0/24", "203.0.113.1", 100)},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)

	list, err := svc.ListConfigs(t.Context(), &routemplspb.ListConfigsRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"mpls0"}, list.Configs)
}

// Test_RouteMPLSService_CreateConfig_InvalidPrefix verifies that a rule whose
// prefix length exceeds the address family's bit width is rejected.
func Test_RouteMPLSService_CreateConfig_InvalidPrefix(t *testing.T) {
	service := newTestService(t)

	rule := makeRule(t, "10.0.0.0/24", "203.0.113.1", 100)
	rule.Prefix.GetV4().PrefixLen = 33

	response, err := service.CreateConfig(t.Context(), &routemplspb.CreateConfigRequest{
		Name:  "mpls0",
		Rules: []*routemplspb.Rule{rule},
	})
	require.Nil(t, response)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// Test_RouteMPLSService_CreateConfig_MixedFamilyTunnel verifies that a
// nexthop tunnelled from an IPv4 source to an IPv6 destination is invalid.
func Test_RouteMPLSService_CreateConfig_MixedFamilyTunnel(t *testing.T) {
	service := newTestService(t)

	response, err := service.CreateConfig(t.Context(), &routemplspb.CreateConfigRequest{
		Name:  "mpls0",
		Rules: []*routemplspb.Rule{makeRule(t, "10.0.0.0/24", "2001:db8::1", 100)},
	})
	require.Nil(t, response)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// Test_RouteMPLSService_UpdateConfig_Unimplemented verifies that the
// deprecated UpdateConfig is refused and changes nothing.
func Test_RouteMPLSService_UpdateConfig_Unimplemented(t *testing.T) {
	svc := newTestService(t)
	ctx := t.Context()

	_, err := svc.CreateConfig(ctx, &routemplspb.CreateConfigRequest{
		Name:  "mpls0",
		Rules: []*routemplspb.Rule{makeRule(t, "10.0.0.0/24", "203.0.113.1", 100)},
	})
	require.NoError(t, err)

	response, err := svc.UpdateConfig(ctx, &routemplspb.UpdateConfigRequest{
		Name: "mpls0",
		Updates: []*routemplspb.UpdateEvent{
			{Event: &routemplspb.UpdateEvent_Withdraw{
				Withdraw: makeRule(t, "10.0.0.0/24", "203.0.113.1", 100),
			}},
		},
	})
	require.Nil(t, response)
	require.Equal(t, codes.Unimplemented, status.Code(err))

	show, err := svc.ShowConfig(ctx, &routemplspb.ShowConfigRequest{Name: "mpls0"})
	require.NoError(t, err)
	require.Len(t, show.Rules, 1)
}

// Test_RouteMPLSService_ShowConfig_FamilyFilter verifies the family filters
// and that shown rules carry the tunnel kind.
func Test_RouteMPLSService_ShowConfig_FamilyFilter(t *testing.T) {
	svc := newTestService(t)
	_, err := svc.CreateConfig(t.Context(), &routemplspb.CreateConfigRequest{
		Name: "mpls0",
		Rules: []*routemplspb.Rule{
			makeRule(t, "10.0.0.0/24", "203.0.113.1", 100),
			makeRule(t, "2001:db8:1::/48", "203.0.113.2", 200),
		},
	})
	require.NoError(t, err)

	cases := []struct {
		name     string
		request  *routemplspb.ShowConfigRequest
		expected []uint32
	}{
		{name: "no filter", request: &routemplspb.ShowConfigRequest{Name: "mpls0"}, expected: []uint32{100, 200}},
		{name: "IPv4 only", request: &routemplspb.ShowConfigRequest{Name: "mpls0", Ipv4Only: true}, expected: []uint32{100}},
		{name: "IPv6 only", request: &routemplspb.ShowConfigRequest{Name: "mpls0", Ipv6Only: true}, expected: []uint32{200}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			show, err := svc.ShowConfig(t.Context(), tc.request)
			require.NoError(t, err)

			labels := []uint32{}
			for _, rule := range show.GetRules() {
				require.Equal(t, routemplspb.ActionKind_ACTION_KIND_TUNNEL, rule.GetNexthop().GetKind())
				labels = append(labels, rule.GetNexthop().GetLabel())
			}
			require.ElementsMatch(t, tc.expected, labels)
		})
	}
}

func Test_RouteMPLSService_ShowConfig_NotFound(t *testing.T) {
	svc := newTestService(t)

	resp, err := svc.ShowConfig(t.Context(), &routemplspb.ShowConfigRequest{Name: "nonexistent"})
	require.Nil(t, resp)
	require.Equal(t, codes.NotFound, status.Code(err))
}

func Test_RouteMPLSService_DeleteConfig_NotFound(t *testing.T) {
	svc := newTestService(t)

	resp, err := svc.DeleteConfig(t.Context(), &routemplspb.DeleteConfigRequest{Name: "nonexistent"})
	require.Nil(t, resp)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_RouteMPLSConfig_BuildRules_NormalizesWeights verifies that a rule's
// nexthop weights keep their shares within a bounded selection map.
func Test_RouteMPLSConfig_BuildRules_NormalizesWeights(t *testing.T) {
	cases := []struct {
		name    string
		weights []uint64
		want    []uint64
	}{
		{name: "shared divisor removed", weights: []uint64{100000, 300000}, want: []uint64{1, 3}},
		{name: "zero weights kept", weights: []uint64{0, 6, 9}, want: []uint64{0, 2, 3}},
		{name: "all zero weights kept", weights: []uint64{0, 0}, want: []uint64{0, 0}},
		{name: "sum at the bound kept", weights: []uint64{1, 3999}, want: []uint64{1, 3999}},
		{name: "sum past the bound scaled down", weights: []uint64{0, 1, 1 << 40}, want: []uint64{0, 1, 3997}},
		{name: "sum past 64 bits scaled down", weights: []uint64{1, math.MaxUint64}, want: []uint64{1, 3998}},
		{name: "scaled shares reduced again", weights: []uint64{4294967295, 4294967294, 4294967293}, want: []uint64{1, 1, 1}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			list := NextHopList{}
			for idx, weight := range tc.weights {
				list.Insert(NextHop{
					Source:      netip.MustParseAddr("192.0.2.1"),
					Destination: netip.AddrFrom4([4]byte{203, 0, 113, byte(idx + 1)}),
					MPLSLabel:   100,
					Weight:      weight,
				})
			}
			prefixes := maptrie.NewMapTrie[netip.Prefix, netip.Addr, NextHopList](0)
			prefixes.InsertOrUpdate(
				netip.MustParsePrefix("10.0.0.0/8"),
				func() NextHopList { return list },
				func(NextHopList) NextHopList { return list },
			)

			rules := (&routeMPLSConfig{Prefixes: prefixes}).BuildRules()

			weights := make([]uint64, 0, len(tc.weights))
			for _, nexthop := range rules[0].Nexthops {
				weights = append(weights, nexthop.Weight)
			}
			require.Equal(t, tc.want, weights)
		})
	}
}
