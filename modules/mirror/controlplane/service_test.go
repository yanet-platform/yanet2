package mirror_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	mirror "github.com/yanet-platform/yanet2/modules/mirror/controlplane"
	mirrorfb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorfb/v1"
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

// Test_MirrorService_ShowConfig_UnknownConfig verifies that reading a config
// that was never published returns NotFound.
func Test_MirrorService_ShowConfig_UnknownConfig(t *testing.T) {
	service := mirror.NewMirrorService(&mockBackend{})

	_, err := service.ShowConfig(t.Context(), fbtest.Receive(mirrorfb.NewShowConfigRequest("missing")))
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_MirrorService_DeleteConfig_UnknownConfig verifies that deleting a config
// that was never published returns NotFound.
func Test_MirrorService_DeleteConfig_UnknownConfig(t *testing.T) {
	service := mirror.NewMirrorService(&mockBackend{})

	_, err := service.DeleteConfig(t.Context(), fbtest.Receive(mirrorfb.NewDeleteConfigRequest("missing")))
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_MirrorService_VlanBounds verifies that a wire endpoint outside
// the VLAN domain cannot wrap into a valid classifier key.
func Test_MirrorService_VlanBounds(t *testing.T) {
	for _, span := range []*filterfb.VlanRangeT{{From: 65536}, {To: 4096}} {
		service := mirror.NewMirrorService(&mockBackend{})
		request := fbtest.Receive(mirrorfb.NewUpdateConfigRequest("config", []*mirrorfb.RuleT{{
			Action: &mirrorfb.ActionT{}, VlanRanges: []*filterfb.VlanRangeT{span},
		}}))
		_, err := service.UpdateConfig(t.Context(), request)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
}

// Test_MirrorService_ShowKeepsHostBits verifies that normalization is
// confined to the classifier and duplicate entries survive publication.
func Test_MirrorService_ShowKeepsHostBits(t *testing.T) {
	backend := &recordingBackend{}
	service := mirror.NewMirrorService(backend)
	network4 := v4net("192.0.2.0/24")
	network4.Addr.Addr++
	network6 := v6net("2001:db8::/32")
	network6.Addr.Lo++
	request := fbtest.Receive(mirrorfb.NewUpdateConfigRequest("config", []*mirrorfb.RuleT{{
		Action:        &mirrorfb.ActionT{Mode: mirrorfb.MirrorModeOUT, Target: "edge"},
		Devices:       []*filterfb.DeviceT{{Name: "eth0"}, {Name: "eth1"}, {Name: "eth0"}},
		VlanRanges:    []*filterfb.VlanRangeT{{From: 3, To: 4}, {To: 4095}},
		Sources4:      []*commonfb.IPv4NetworkT{network4, network4},
		Destinations6: []*commonfb.IPv6NetworkT{network6},
	}}))
	expected := request.UnPack()
	_, err := service.UpdateConfig(t.Context(), request)
	require.NoError(t, err)
	response, err := service.ShowConfig(t.Context(), fbtest.Receive(mirrorfb.NewShowConfigRequest("config")))
	require.NoError(t, err)
	shown := fbtest.Receive(response)
	require.Equal(t, request.Table().Bytes, shown.Table().Bytes)
	require.Equal(t, expected.Rules, shown.UnPack().Rules)
	require.Empty(t, backend.rules[0].Counter)
	require.Equal(t, mirrorshm.ModeOut, backend.rules[0].Mode)
	require.Equal(t, "edge", backend.rules[0].Target)
	require.Equal(t, "eth0", backend.rules[0].Devices[0].Name)
	require.Equal(t, "eth1", backend.rules[0].Devices[1].Name)
	require.Equal(t, uint16(4095), backend.rules[0].VlanRanges[1].To)
	require.Equal(t, xnetip.MustParseContiguous4("192.0.2.0/24"), backend.rules[0].Src4s[0])
	require.Equal(t, xnetip.MustParseBiContiguous("2001:db8::/32"), backend.rules[0].Dst6s[0])
}

// Test_MirrorService_RejectsExpandedVectors verifies that repeating a rule
// cannot make the compiler allocate more filters than the input can hold.
func Test_MirrorService_RejectsExpandedVectors(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	rule := (&mirrorfb.RuleT{
		Action:     &mirrorfb.ActionT{},
		VlanRanges: []*filterfb.VlanRangeT{{To: 4095}, {To: 100}, {To: 200}},
	}).Pack(builder)
	offsets := make([]flatbuffers.UOffsetT, 64)
	for idx := range offsets {
		offsets[idx] = rule
	}
	rules := builder.CreateVectorOfTables(offsets)
	name := builder.CreateString("test")
	mirrorfb.UpdateConfigRequestStart(builder)
	mirrorfb.UpdateConfigRequestAddName(builder, name)
	mirrorfb.UpdateConfigRequestAddRules(builder, rules)
	builder.Finish(mirrorfb.UpdateConfigRequestEnd(builder))
	request := mirrorfb.GetRootAsUpdateConfigRequest(builder.FinishedBytes(), 0)
	service := mirror.NewMirrorService(&mockBackend{})
	_, err := service.UpdateConfig(t.Context(), request)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// v4net builds an IPv4 network from CIDR or explicit address/mask text.
func v4net(text string) *commonfb.IPv4NetworkT {
	return commonfb.NewIPv4Network(xnetip.MustParseNetwork4(text))
}

// v6net builds an IPv6 network from CIDR or explicit address/mask text.
func v6net(text string) *commonfb.IPv6NetworkT {
	return commonfb.NewIPv6Network(xnetip.MustParseNetwork6(text))
}

// Test_MirrorService_UpdateConfig_RejectsOutOfClassMasks verifies that a gap
// in an IPv4 mask or within either 64-bit half of an IPv6 mask invalidates
// the entire update.
func Test_MirrorService_UpdateConfig_RejectsOutOfClassMasks(t *testing.T) {
	tests := []struct {
		name string
		rule *mirrorfb.RuleT
	}{
		{
			name: "non-contiguous IPv4 source mask",
			rule: &mirrorfb.RuleT{
				VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
				Action:     &mirrorfb.ActionT{Target: "device0"},
				Sources4:   []*commonfb.IPv4NetworkT{v4net("192.0.2.0/255.0.255.0")},
			},
		},
		{
			name: "IPv6 destination mask with a hole inside a half",
			rule: &mirrorfb.RuleT{
				VlanRanges:    []*filterfb.VlanRangeT{{To: 4095}},
				Action:        &mirrorfb.ActionT{Target: "device0"},
				Destinations6: []*commonfb.IPv6NetworkT{v6net("2001:db8::/ffff:0:ffff::")},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			service := mirror.NewMirrorService(&mockBackend{})

			_, err := service.UpdateConfig(t.Context(), fbtest.Receive(mirrorfb.NewUpdateConfigRequest("config", []*mirrorfb.RuleT{tc.rule})))
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

// Test_MirrorService_UpdateConfig_AcceptsV6MaskHoleAtHalfBoundary verifies that an IPv6
// mask with its hole exactly at the /64 boundary reaches the backend.
func Test_MirrorService_UpdateConfig_AcceptsV6MaskHoleAtHalfBoundary(t *testing.T) {
	backend := &recordingBackend{}
	service := mirror.NewMirrorService(backend)

	const network = "2001:db8::/ffff:ffff:ffff:0:ffff::"

	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(mirrorfb.NewUpdateConfigRequest("config", []*mirrorfb.RuleT{
		{
			VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
			Action:     &mirrorfb.ActionT{Target: "device0"},
			Sources6:   []*commonfb.IPv6NetworkT{v6net(network)},
		},
	})))
	require.NoError(t, err)

	require.Len(t, backend.rules, 1)
	require.Equal(t, []xnetip.BiContiguous{xnetip.MustParseBiContiguous(network)}, backend.rules[0].Src6s)
}

// Test_MirrorService_UpdateConfig_PreservesWithinFamilyNetworkOrder verifies that the
// networks of every family-typed list reach the backend in request order.
func Test_MirrorService_UpdateConfig_PreservesWithinFamilyNetworkOrder(t *testing.T) {
	backend := &recordingBackend{}
	service := mirror.NewMirrorService(backend)

	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(mirrorfb.NewUpdateConfigRequest("config", []*mirrorfb.RuleT{
		{
			VlanRanges:    []*filterfb.VlanRangeT{{To: 4095}},
			Action:        &mirrorfb.ActionT{Target: "device0"},
			Sources4:      []*commonfb.IPv4NetworkT{v4net("192.0.2.0/24"), v4net("10.0.0.0/8")},
			Sources6:      []*commonfb.IPv6NetworkT{v6net("2001:db8:1::/48"), v6net("2001:db8::/32")},
			Destinations4: []*commonfb.IPv4NetworkT{v4net("203.0.113.0/24"), v4net("198.51.100.0/24")},
			Destinations6: []*commonfb.IPv6NetworkT{v6net("2001:db8:2::/48"), v6net("2001:db8:3::/48")},
		},
	})))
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

// Test_MirrorService_ListPublished verifies that only the published
// configuration is listed, from its successful update until deletion.
func Test_MirrorService_ListPublished(t *testing.T) {
	ctx := t.Context()
	service := newNativeService(t, 16*datasize.MB)
	update := mirrorfb.NewUpdateConfigRequest("mirror0", []*mirrorfb.RuleT{{
		Action:     &mirrorfb.ActionT{Target: "port0", Mode: mirrorfb.MirrorModeIN, Counter: "copies"},
		VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
	}})
	updated, err := service.UpdateConfig(ctx, fbtest.Receive(update))
	require.NoError(t, err)
	require.NotNil(t, fbtest.Receive(updated))

	request := fbtest.Receive(mirrorfb.NewListConfigsRequest())
	list, err := service.ListConfigs(ctx, request)
	require.NoError(t, err)
	require.Equal(t, []string{"mirror0"}, fbtest.Receive(list).UnPack().Configs)

	deleted, err := service.DeleteConfig(ctx, fbtest.Receive(mirrorfb.NewDeleteConfigRequest("mirror0")))
	require.NoError(t, err)
	require.NotNil(t, fbtest.Receive(deleted))
	list, err = service.ListConfigs(ctx, request)
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(list).ConfigsLength())
}

// Test_MirrorService_UpdateConfig_ReportsRefusalStatuses verifies that an
// update the real backend refuses reports the status of the refusal's kind.
//
// An empty ruleset, an over-long counter name and an unknown mode report an
// invalid argument, exhausted agent memory exhausted resources, and none of
// them publishes the configuration.
func Test_MirrorService_UpdateConfig_ReportsRefusalStatuses(t *testing.T) {
	counted := make([]*mirrorfb.RuleT, 8192)
	for idx := range counted {
		counted[idx] = &mirrorfb.RuleT{
			VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
			Action:     &mirrorfb.ActionT{Target: "port0", Counter: fmt.Sprintf("counter-%d", idx)},
		}
	}

	cases := []struct {
		name        string
		agentMemory datasize.ByteSize
		rules       []*mirrorfb.RuleT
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
			rules: []*mirrorfb.RuleT{{
				VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
				Action:     &mirrorfb.ActionT{Target: "port0", Counter: strings.Repeat("c", 128)},
			}},
			code: codes.InvalidArgument,
		},
		{
			name:        "unknown mode",
			agentMemory: 16 * datasize.MB,
			rules: []*mirrorfb.RuleT{{
				VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
				Action:     &mirrorfb.ActionT{Target: "port0", Mode: mirrorfb.MirrorMode(7)},
			}},
			code: codes.InvalidArgument,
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

			_, err := service.UpdateConfig(t.Context(), fbtest.Receive(mirrorfb.NewUpdateConfigRequest("mirror0", tc.rules)))
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			_, err = service.ShowConfig(t.Context(), fbtest.Receive(mirrorfb.NewShowConfigRequest("mirror0")))
			require.Equal(t, codes.NotFound, status.Code(err), "a refused update publishes nothing")
		})
	}
}
