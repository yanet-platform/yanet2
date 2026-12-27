package route_mpls

import (
	"errors"
	"math"
	"net/netip"
	"sync/atomic"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/maptrie"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsshm"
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

// makeRule builds a tunnel with an IPv4 source regardless of the inner family.
func makeRule(t *testing.T, cidr, destination string, label uint32) *routemplsfb.RuleT {
	t.Helper()
	builder := flatbuffers.NewBuilder(0)
	prefix, err := commonfb.PutIPPrefix(builder, netip.MustParsePrefix(cidr))
	require.NoError(t, err)
	builder.Finish(prefix)
	return &routemplsfb.RuleT{
		Prefix: commonfb.GetRootAsIPPrefix(builder.FinishedBytes(), 0).UnPack(),
		Nexthop: &routemplsfb.NextHopT{
			Label:         label,
			SourceIp:      commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
			DestinationIp: commonfb.NewIPAddressFromAddr(netip.MustParseAddr(destination)),
			Weight:        1, Counter: "test-counter",
		},
	}
}

// createRequest builds a full replacement for the shared test name.
func createRequest(rules ...*routemplsfb.RuleT) *routemplsfb.CreateConfigRequest {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routemplsfb.CreateConfigRequestT{Name: "mpls0", Rules: rules}).Pack(builder))
	return routemplsfb.GetRootAsCreateConfigRequest(builder.FinishedBytes(), 0)
}

// Test_RouteMPLSService_CreateConfig_Replace verifies that a second
// publication can clear every path without deleting the configuration.
func Test_RouteMPLSService_CreateConfig_Replace(t *testing.T) {
	service := NewRouteMPLSService(&mockBackend{})
	ctx := t.Context()
	_, err := service.CreateConfig(ctx, createRequest(makeRule(t, "10.0.0.0/24", "203.0.113.1", 100)))
	require.NoError(t, err)
	response, err := service.CreateConfig(ctx, createRequest())
	require.NoError(t, err)
	require.NotNil(t, fbtest.Receive(response))
	list, err := service.ListConfigs(ctx, &routemplsfb.ListConfigsRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{"mpls0"}, fbtest.Receive(list).UnPack().Configs)
	shown, err := service.ShowConfig(ctx, fbtest.Receive(routemplsfb.NewShowConfigRequest("mpls0")))
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(shown).RulesLength())
}

// Test_RouteMPLSService_CreateConfig_InvalidRule verifies that malformed
// networks and tunnel endpoints cannot reach publication.
func Test_RouteMPLSService_CreateConfig_InvalidRule(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*routemplsfb.RuleT)
	}{
		{"prefix length above 32", func(rule *routemplsfb.RuleT) { rule.Prefix.V4.PrefixLen = 33 }},
		{"missing family", func(rule *routemplsfb.RuleT) { rule.Prefix.V4 = nil }},
		{"two families", func(rule *routemplsfb.RuleT) {
			rule.Prefix.V6 = &commonfb.IPv6PrefixT{Addr: &commonfb.IPv6AddressT{}}
		}},
		{"missing source", func(rule *routemplsfb.RuleT) { rule.Nexthop.SourceIp = nil }},
		{"short destination", func(rule *routemplsfb.RuleT) { rule.Nexthop.DestinationIp.Addr = []byte{1} }},
		{"mixed tunnel families", func(rule *routemplsfb.RuleT) {
			rule.Nexthop.DestinationIp = commonfb.NewIPAddressFromAddr(netip.MustParseAddr("2001:db8::1"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := NewRouteMPLSService(&mockBackend{})
			rule := makeRule(t, "10.0.0.0/24", "203.0.113.1", 100)
			tc.change(rule)
			response, err := service.CreateConfig(t.Context(), createRequest(rule))
			require.Nil(t, response)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

// Test_RouteMPLSService_ShowConfig_ECMP verifies that replacing a path
// keeps its position and a failed replacement leaves every path visible.
func Test_RouteMPLSService_ShowConfig_ECMP(t *testing.T) {
	service := NewRouteMPLSService(&flakyBackend{})
	first := makeRule(t, "10.0.0.0/24", "203.0.113.1", 100)
	second := makeRule(t, "10.0.0.0/24", "203.0.113.2", 100)
	third := makeRule(t, "10.0.0.0/24", "203.0.113.1", 200)
	replacement := makeRule(t, "10.0.0.0/24", "203.0.113.1", 100)
	replacement.Nexthop.Weight = math.MaxUint64
	replacement.Nexthop.Counter = "changed"
	ctx := t.Context()
	_, err := service.CreateConfig(ctx, createRequest(first, second, third, replacement))
	require.NoError(t, err)
	_, err = service.CreateConfig(ctx, createRequest())
	require.Error(t, err)
	shown, err := service.ShowConfig(ctx, fbtest.Receive(routemplsfb.NewShowConfigRequest("mpls0")))
	require.NoError(t, err)
	expected := []*routemplsfb.RuleT{replacement, second, third}
	for _, rule := range expected {
		rule.Nexthop.Kind = routemplsfb.ActionKindACTION_KIND_TUNNEL
	}
	require.Equal(t, expected, fbtest.Receive(shown).UnPack().Rules)
}

// Test_RouteMPLSService_ShowConfig_FamilyFilter verifies that filtering
// uses the prefix family independently of the tunnel family.
func Test_RouteMPLSService_ShowConfig_FamilyFilter(t *testing.T) {
	service := NewRouteMPLSService(&mockBackend{})
	_, err := service.CreateConfig(t.Context(), createRequest(
		makeRule(t, "10.0.0.0/24", "203.0.113.1", 100),
		makeRule(t, "2001:db8:1::/48", "203.0.113.2", 200),
	))
	require.NoError(t, err)
	for _, tc := range []struct {
		name       string
		ipv4, ipv6 bool
		expected   []uint32
	}{
		{"no filter", false, false, []uint32{100, 200}},
		{"IPv4 only", true, false, []uint32{100}},
		{"IPv6 only", false, true, []uint32{200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			request := routemplsfb.ShowConfigRequestT{Name: "mpls0", Ipv4Only: tc.ipv4, Ipv6Only: tc.ipv6}
			builder.Finish(request.Pack(builder))
			shown, err := service.ShowConfig(t.Context(), routemplsfb.GetRootAsShowConfigRequest(builder.FinishedBytes(), 0))
			require.NoError(t, err)
			var labels []uint32
			for _, rule := range fbtest.Receive(shown).UnPack().Rules {
				labels = append(labels, rule.Nexthop.Label)
			}
			require.ElementsMatch(t, tc.expected, labels)
		})
	}
}

// Test_RouteMPLSService_UnknownConfig verifies that reads and deletions
// return NotFound for an unpublished name.
func Test_RouteMPLSService_UnknownConfig(t *testing.T) {
	service := NewRouteMPLSService(&mockBackend{})
	_, err := service.ShowConfig(t.Context(), fbtest.Receive(routemplsfb.NewShowConfigRequest("missing")))
	require.Equal(t, codes.NotFound, status.Code(err))
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routemplsfb.DeleteConfigRequestT{Name: "missing"}).Pack(builder))
	_, err = service.DeleteConfig(t.Context(), routemplsfb.GetRootAsDeleteConfigRequest(builder.FinishedBytes(), 0))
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
			list := nextHopList{}
			for idx, weight := range tc.weights {
				list = list.Insert(routemplsshm.Nexthop{
					Source:      netip.MustParseAddr("192.0.2.1"),
					Destination: netip.AddrFrom4([4]byte{203, 0, 113, byte(idx + 1)}),
					MPLSLabel:   100,
					Weight:      weight,
				})
			}
			prefixes := maptrie.NewMapTrie[netip.Prefix, netip.Addr, nextHopList](0)
			prefixes.InsertOrUpdate(
				netip.MustParsePrefix("10.0.0.0/8"),
				func() nextHopList { return list },
				func(nextHopList) nextHopList { return list },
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
