package mirror_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/xnetip"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	mirror "github.com/yanet-platform/yanet2/modules/mirror/controlplane"
	mirrorpb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorpb/v1"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorshm"
)

// mockModuleHandle is a shared-memory handle whose release always succeeds.
type mockModuleHandle struct{}

func (m *mockModuleHandle) Free() error {
	return nil
}

// mockBackend publishes every config, hands out a fresh handle and finds
// nothing to delete in the dataplane.
type mockBackend struct{}

func (m *mockBackend) Update(name string, payload mirror.RuleSet) (crud.Handle, error) {
	return &mockModuleHandle{}, nil
}

func (m *mockBackend) Delete(name string) error {
	return cpconfig.ErrNotFound
}

// recordingBackend captures the rules handed to the update so a test
// can inspect what the service sends to shared memory.
type recordingBackend struct {
	mockBackend

	rules []mirrorshm.MirrorRule
}

func (m *recordingBackend) Update(name string, payload mirror.RuleSet) (crud.Handle, error) {
	m.rules = payload.Compiled
	return &mockModuleHandle{}, nil
}

// v4net builds an IPv4Network message from xnetip network text, in any
// form xnetip parsing accepts: CIDR or an explicit address/mask.
func v4net(s string) *commonpb.IPv4Network {
	return commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4(s))
}

// v6net builds an IPv6Network message the same way.
func v6net(s string) *commonpb.IPv6Network {
	return commonpb.NewIPv6NetworkFrom6(xnetip.MustParseNetwork6(s))
}

// TestShowConfigUnknownConfig verifies that ShowConfig reports NotFound for
// a config name that was never applied.
func TestShowConfigUnknownConfig(t *testing.T) {
	svc := mirror.NewMirrorService(&mockBackend{})

	_, err := svc.ShowConfig(t.Context(), &mirrorpb.ShowConfigRequest{Name: "missing"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestDeleteConfigUnknownConfig verifies that DeleteConfig reports NotFound
// for a config name that was never applied.
func TestDeleteConfigUnknownConfig(t *testing.T) {
	svc := mirror.NewMirrorService(&mockBackend{})

	_, err := svc.DeleteConfig(t.Context(), &mirrorpb.DeleteConfigRequest{Name: "missing"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestUpdateConfigRejectsOutOfClassMasks verifies that UpdateConfig
// enforces the filter compiler's mask classes on the network lists.
//
// A non-contiguous IPv4 mask and an IPv6 mask with a hole inside a
// 64-bit half are both rejected.
func TestUpdateConfigRejectsOutOfClassMasks(t *testing.T) {
	tests := []struct {
		name string
		rule *mirrorpb.Rule
	}{
		{
			name: "non-contiguous IPv4 source mask",
			rule: &mirrorpb.Rule{
				VlanRanges: []*filterpb.VlanRange{{To: 4095}},
				Action:     &mirrorpb.Action{Target: "device0"},
				Sources4:   []*commonpb.IPv4Network{v4net("192.0.2.0/255.0.255.0")},
			},
		},
		{
			name: "IPv6 destination mask with a hole inside a half",
			rule: &mirrorpb.Rule{
				VlanRanges:    []*filterpb.VlanRange{{To: 4095}},
				Action:        &mirrorpb.Action{Target: "device0"},
				Destinations6: []*commonpb.IPv6Network{v6net("2001:db8::/ffff:0:ffff::")},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := mirror.NewMirrorService(&mockBackend{})

			_, err := svc.UpdateConfig(t.Context(), &mirrorpb.UpdateConfigRequest{
				Name:  "config",
				Rules: []*mirrorpb.Rule{tt.rule},
			})
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

// TestUpdateConfigAcceptsV6MaskHoleAtHalfBoundary verifies that an IPv6
// mask with its hole exactly at the /64 boundary reaches the backend.
func TestUpdateConfigAcceptsV6MaskHoleAtHalfBoundary(t *testing.T) {
	backend := &recordingBackend{}
	svc := mirror.NewMirrorService(backend)

	const network = "2001:db8::/ffff:ffff:ffff:0:ffff::"

	_, err := svc.UpdateConfig(t.Context(), &mirrorpb.UpdateConfigRequest{
		Name: "config",
		Rules: []*mirrorpb.Rule{
			{
				VlanRanges: []*filterpb.VlanRange{{To: 4095}},
				Action:     &mirrorpb.Action{Target: "device0"},
				Sources6:   []*commonpb.IPv6Network{v6net(network)},
			},
		},
	})
	require.NoError(t, err)

	require.Len(t, backend.rules, 1)
	require.Equal(t, []xnetip.BiContiguous{xnetip.MustParseBiContiguous(network)}, backend.rules[0].Src6s)
}

// TestUpdateConfigPreservesWithinFamilyNetworkOrder verifies that the
// networks of every family-typed list reach the backend in request order.
func TestUpdateConfigPreservesWithinFamilyNetworkOrder(t *testing.T) {
	backend := &recordingBackend{}
	svc := mirror.NewMirrorService(backend)

	_, err := svc.UpdateConfig(t.Context(), &mirrorpb.UpdateConfigRequest{
		Name: "config",
		Rules: []*mirrorpb.Rule{
			{
				VlanRanges:    []*filterpb.VlanRange{{To: 4095}},
				Action:        &mirrorpb.Action{Target: "device0"},
				Sources4:      []*commonpb.IPv4Network{v4net("192.0.2.0/24"), v4net("10.0.0.0/8")},
				Sources6:      []*commonpb.IPv6Network{v6net("2001:db8:1::/48"), v6net("2001:db8::/32")},
				Destinations4: []*commonpb.IPv4Network{v4net("203.0.113.0/24"), v4net("198.51.100.0/24")},
				Destinations6: []*commonpb.IPv6Network{v6net("2001:db8:2::/48"), v6net("2001:db8:3::/48")},
			},
		},
	})
	require.NoError(t, err)

	require.Len(t, backend.rules, 1)
	rule := backend.rules[0]
	require.Equal(t, []xnetip.Contiguous[xnetip.Network4]{
		xnetip.MustParseContiguous4("192.0.2.0/24"),
		xnetip.MustParseContiguous4("10.0.0.0/8"),
	}, rule.Src4s)
	require.Equal(t, []xnetip.BiContiguous{
		xnetip.MustParseBiContiguous("2001:db8:1::/48"),
		xnetip.MustParseBiContiguous("2001:db8::/32"),
	}, rule.Src6s)
	require.Equal(t, []xnetip.Contiguous[xnetip.Network4]{
		xnetip.MustParseContiguous4("203.0.113.0/24"),
		xnetip.MustParseContiguous4("198.51.100.0/24"),
	}, rule.Dst4s)
	require.Equal(t, []xnetip.BiContiguous{
		xnetip.MustParseBiContiguous("2001:db8:2::/48"),
		xnetip.MustParseBiContiguous("2001:db8:3::/48"),
	}, rule.Dst6s)
}

// newNativeService returns a mirror service publishing through the real
// backend on an agent of the memory limit.
//
// The agent is attached to a one-worker dataplane that loads the mirror
// module.
func newNativeService(t *testing.T, agentMemory datasize.ByteSize) *mirror.MirrorService {
	t.Helper()

	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(64 * datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{"mirror"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "mirror", uint64(agentMemory))
	require.NoError(t, err)
	return mirror.NewMirrorService(mirror.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
}

// Test_MirrorService_UpdateConfig_ReportsRefusalStatuses verifies that an
// update the real backend refuses reports the status of the refusal's kind.
//
// An empty ruleset, an over-long counter name and an unknown mode report an
// invalid argument, exhausted agent memory exhausted resources, and none of
// them publishes the configuration.
func Test_MirrorService_UpdateConfig_ReportsRefusalStatuses(t *testing.T) {
	counted := make([]*mirrorpb.Rule, 8192)
	for idx := range counted {
		counted[idx] = &mirrorpb.Rule{VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Action: &mirrorpb.Action{Target: "port0", Counter: fmt.Sprintf("counter-%d", idx)}}
	}

	cases := []struct {
		name        string
		agentMemory datasize.ByteSize
		rules       []*mirrorpb.Rule
		code        codes.Code
	}{
		{
			name:        "empty ruleset",
			agentMemory: 16 * datasize.MB,
			code:        codes.InvalidArgument,
		},
		{
			name:        "over-long counter name",
			agentMemory: 16 * datasize.MB,
			rules:       []*mirrorpb.Rule{{VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Action: &mirrorpb.Action{Target: "port0", Counter: strings.Repeat("c", 128)}}},
			code:        codes.InvalidArgument,
		},
		{
			name:        "unknown mode",
			agentMemory: 16 * datasize.MB,
			rules:       []*mirrorpb.Rule{{VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Action: &mirrorpb.Action{Target: "port0", Mode: mirrorpb.MirrorMode(7)}}},
			code:        codes.InvalidArgument,
		},
		{
			name:        "agent memory exhausted",
			agentMemory: datasize.MB,
			rules:       counted,
			code:        codes.ResourceExhausted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := newNativeService(t, tc.agentMemory)

			_, err := service.UpdateConfig(t.Context(), &mirrorpb.UpdateConfigRequest{Name: "mirror0", Rules: tc.rules})
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			_, err = service.ShowConfig(t.Context(), &mirrorpb.ShowConfigRequest{Name: "mirror0"})
			require.Equal(t, codes.NotFound, status.Code(err), "a refused update publishes nothing")
		})
	}
}
