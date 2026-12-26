package forward_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// mockModuleHandle is a shared-memory handle whose release always succeeds.
type mockModuleHandle struct{}

func (m *mockModuleHandle) Free() error {
	return nil
}

// mockBackend publishes every config, hands out a fresh handle, reads no
// counters and finds nothing to delete in the dataplane.
type mockBackend struct{}

func (m *mockBackend) Update(name string, payload forward.RuleSet) (crud.Handle, error) {
	return &mockModuleHandle{}, nil
}

func (m *mockBackend) Delete(name string) error {
	return cpconfig.ErrNotFound
}

func (m *mockBackend) ModuleCounters(name string, counterNames []string) ([]forward.CounterView, error) {
	return nil, nil
}

type blockingMetricsBackend struct {
	mockBackend
	entered chan struct{}
	release chan struct{}
}

func (m *blockingMetricsBackend) ModuleCounters(name string, counterNames []string) ([]forward.CounterView, error) {
	m.entered <- struct{}{}
	<-m.release
	return nil, nil
}

// recordingBackend captures the rules handed to the update so a test can
// inspect what the service sends to shared memory.
//
// Only single-goroutine tests may use it: the captured rules are not
// guarded against concurrent updates.
type recordingBackend struct {
	mockBackend

	rules []forwardshm.ForwardRule
}

func (m *recordingBackend) Update(name string, payload forward.RuleSet) (crud.Handle, error) {
	m.rules = payload.Compiled
	return &mockModuleHandle{}, nil
}

// counterQueryBackend records every counterNames slice handed to
// ModuleCounters and always answers with a single view named "rx", the
// generic per-module counter every module registers alongside its own.
type counterQueryBackend struct {
	mockBackend

	queries [][]string
}

func (m *counterQueryBackend) ModuleCounters(name string, counterNames []string) ([]forward.CounterView, error) {
	m.queries = append(m.queries, counterNames)
	return []forward.CounterView{
		{Device: "dev0", Pipeline: "pipe0", Function: "func0", Chain: "chain0", Name: "rx", Values: [][]uint64{{1, 100}}},
	}, nil
}

// Test_ForwardService_ShowConfig_UnknownConfig verifies that ShowConfig reports NotFound for
// a config name that was never applied.
func Test_ForwardService_ShowConfig_UnknownConfig(t *testing.T) {
	svc := forward.NewForwardService(&mockBackend{})

	_, err := svc.ShowConfig(t.Context(), fbtest.Receive(forwardfb.NewShowConfigRequest("missing")))
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_ForwardService_DeleteConfig_UnknownConfig verifies that DeleteConfig reports NotFound
// for a config name that was never applied.
func Test_ForwardService_DeleteConfig_UnknownConfig(t *testing.T) {
	svc := forward.NewForwardService(&mockBackend{})

	_, err := svc.DeleteConfig(t.Context(), fbtest.Receive(forwardfb.NewDeleteConfigRequest("missing")))
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_ForwardService_ShowConfig_EmptyRules verifies that ShowConfig succeeds with an empty
// rule list for a config that was applied without rules.
func Test_ForwardService_ShowConfig_EmptyRules(t *testing.T) {
	svc := forward.NewForwardService(&mockBackend{})

	_, err := svc.UpdateConfig(t.Context(), fbtest.Receive(forwardfb.NewUpdateConfigRequest("empty", nil)))
	require.NoError(t, err)

	response, err := svc.ShowConfig(t.Context(), fbtest.Receive(forwardfb.NewShowConfigRequest("empty")))
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(response).RulesLength())
}

// Test_ForwardService_Counters verifies that every reader sees the same
// effective name and the input survives a second publication unchanged.
func Test_ForwardService_Counters(t *testing.T) {
	backend := &recordingBackend{}
	service := forward.NewForwardService(backend)
	request := fbtest.Receive(forwardfb.NewUpdateConfigRequest("config", []*forwardfb.RuleT{
		{Action: &forwardfb.ActionT{Target: "device0"}},
		{Action: &forwardfb.ActionT{Target: "device0", Counter: "custom"}},
		{Action: &forwardfb.ActionT{}},
	}))
	before := request.UnPack()
	for range 2 {
		_, err := service.UpdateConfig(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, before, request.UnPack())

		response, err := service.ShowConfig(t.Context(), fbtest.Receive(forwardfb.NewShowConfigRequest("config")))
		require.NoError(t, err)
		stored := fbtest.Receive(response).UnPack()
		require.Equal(t, "config", stored.Name)
		require.Len(t, stored.Rules, 3)
		require.Len(t, backend.rules, 3)
		for idx, want := range []string{"to_device0", "custom", "to_"} {
			require.Equal(t, want, stored.Rules[idx].Action.Counter)
			require.Equal(t, want, backend.rules[idx].Counter)
		}
	}
}

// Test_ForwardService_VlanBounds verifies that a wire endpoint outside
// the VLAN domain cannot wrap into a valid classifier key.
func Test_ForwardService_VlanBounds(t *testing.T) {
	for _, span := range []*filterfb.VlanRangeT{{From: 65536}, {To: 4096}} {
		service := forward.NewForwardService(&mockBackend{})
		request := fbtest.Receive(forwardfb.NewUpdateConfigRequest("config", []*forwardfb.RuleT{{
			Action: &forwardfb.ActionT{}, VlanRanges: []*filterfb.VlanRangeT{span},
		}}))
		_, err := service.UpdateConfig(t.Context(), request)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
}

// Test_ForwardService_ShowKeepsHostBits verifies that normalization is
// confined to the classifier and duplicate entries survive publication.
func Test_ForwardService_ShowKeepsHostBits(t *testing.T) {
	backend := &recordingBackend{}
	service := forward.NewForwardService(backend)
	network4 := v4net("192.0.2.0/24")
	network4.Addr.Addr++
	network6 := v6net("2001:db8::/32")
	network6.Addr.Lo++
	request := fbtest.Receive(forwardfb.NewUpdateConfigRequest("config", []*forwardfb.RuleT{{
		Action:        &forwardfb.ActionT{Mode: forwardfb.ForwardModeOUT, Target: "edge"},
		Devices:       []*filterfb.DeviceT{{Name: "eth0"}, {Name: "eth1"}, {Name: "eth0"}},
		VlanRanges:    []*filterfb.VlanRangeT{{From: 3, To: 4}, {To: 4095}},
		Sources4:      []*commonfb.IPv4NetworkT{network4, network4},
		Destinations6: []*commonfb.IPv6NetworkT{network6},
	}}))
	expected := request.UnPack()
	expected.Rules[0].Action.Counter = "to_edge"
	_, err := service.UpdateConfig(t.Context(), request)
	require.NoError(t, err)
	clear(request.Table().Bytes)
	response, err := service.ShowConfig(t.Context(), fbtest.Receive(forwardfb.NewShowConfigRequest("config")))
	require.NoError(t, err)
	require.Equal(t, expected.Rules, fbtest.Receive(response).UnPack().Rules)
	require.Equal(t, xnetip.MustParseContiguous4("192.0.2.0/24"), backend.rules[0].Src4s[0])
	require.Equal(t, xnetip.MustParseBiContiguous("2001:db8::/32"), backend.rules[0].Dst6s[0])
}

// v4net builds an IPv4Network message from xnetip network text, in any
// form xnetip parsing accepts: CIDR or an explicit address/mask.
func v4net(s string) *commonfb.IPv4NetworkT {
	return commonfb.NewIPv4Network(xnetip.MustParseNetwork4(s))
}

// v6net builds an IPv6Network message the same way.
func v6net(s string) *commonfb.IPv6NetworkT {
	return commonfb.NewIPv6Network(xnetip.MustParseNetwork6(s))
}

// Test_ForwardService_UpdateConfig_RejectsOutOfClassMasks verifies that UpdateConfig
// enforces the filter compiler's mask classes on the network lists.
//
// A non-contiguous IPv4 mask and an IPv6 mask with a hole inside a
// 64-bit half are both rejected.
func Test_ForwardService_UpdateConfig_RejectsOutOfClassMasks(t *testing.T) {
	tests := []struct {
		name string
		rule *forwardfb.RuleT
	}{
		{
			name: "non-contiguous IPv4 source mask",
			rule: &forwardfb.RuleT{
				VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
				Action:     &forwardfb.ActionT{Target: "device0"},
				Sources4:   []*commonfb.IPv4NetworkT{v4net("192.0.2.0/255.0.255.0")},
			},
		},
		{
			name: "IPv6 destination mask with a hole inside a half",
			rule: &forwardfb.RuleT{
				VlanRanges:    []*filterfb.VlanRangeT{{To: 4095}},
				Action:        &forwardfb.ActionT{Target: "device0"},
				Destinations6: []*commonfb.IPv6NetworkT{v6net("2001:db8::/ffff:0:ffff::")},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := forward.NewForwardService(&mockBackend{})

			_, err := svc.UpdateConfig(t.Context(), fbtest.Receive(forwardfb.NewUpdateConfigRequest("config", []*forwardfb.RuleT{tc.rule})))
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

// Test_ForwardService_UpdateConfig_AcceptsV6MaskHoleAtHalfBoundary verifies that an IPv6
// mask with its hole exactly at the /64 boundary reaches the backend.
func Test_ForwardService_UpdateConfig_AcceptsV6MaskHoleAtHalfBoundary(t *testing.T) {
	backend := &recordingBackend{}
	svc := forward.NewForwardService(backend)

	const network = "2001:db8::/ffff:ffff:ffff:0:ffff::"

	_, err := svc.UpdateConfig(t.Context(), fbtest.Receive(forwardfb.NewUpdateConfigRequest("config", []*forwardfb.RuleT{
		{
			VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
			Action:     &forwardfb.ActionT{Target: "device0"},
			Sources6:   []*commonfb.IPv6NetworkT{v6net(network)},
		},
	})))
	require.NoError(t, err)

	require.Len(t, backend.rules, 1)
	require.Equal(t, []xnetip.BiContiguous{xnetip.MustParseBiContiguous(network)}, backend.rules[0].Src6s)
}

// Test_ForwardService_UpdateConfig_PreservesWithinFamilyNetworkOrder verifies that the
// networks of every family-typed list reach the backend in request order.
func Test_ForwardService_UpdateConfig_PreservesWithinFamilyNetworkOrder(t *testing.T) {
	backend := &recordingBackend{}
	svc := forward.NewForwardService(backend)

	_, err := svc.UpdateConfig(t.Context(), fbtest.Receive(forwardfb.NewUpdateConfigRequest("config", []*forwardfb.RuleT{
		{
			VlanRanges:    []*filterfb.VlanRangeT{{To: 4095}},
			Action:        &forwardfb.ActionT{Target: "device0"},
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

// Test_ForwardService_Metrics_ExactTagNeverReadsForeignCounter verifies that an exact
// "counter" tag naming a counter outside a config's own rule set never
// reaches the dataplane read, so a generic per-module counter such as "rx"
// can never surface mislabeled under the forward_rule_* family.
func Test_ForwardService_Metrics_ExactTagNeverReadsForeignCounter(t *testing.T) {
	backend := &counterQueryBackend{}
	svc := forward.NewForwardService(backend)

	_, err := svc.UpdateConfig(t.Context(), fbtest.Receive(forwardfb.NewUpdateConfigRequest("config", []*forwardfb.RuleT{
		{VlanRanges: []*filterfb.VlanRangeT{{To: 4095}}, Action: &forwardfb.ActionT{Target: "device0", Counter: "to_device0"}},
	})))
	require.NoError(t, err)

	all, err := svc.Metrics(metrics.Label{Name: "counter", Value: "rx"})
	require.NoError(t, err)

	for _, metric := range all {
		require.NotContains(t, metric.Name, "forward_rule")
	}
	require.Empty(t, backend.queries, "rx is not one of the config's own rule counters, so ModuleCounters must never be called")
}

// failingMetricsBackend fails every counter read, as a backend whose
// generation pin is refused does.
type failingMetricsBackend struct {
	mockBackend
}

func (m *failingMetricsBackend) ModuleCounters(name string, counterNames []string) ([]forward.CounterView, error) {
	return nil, errors.New("pin refused")
}

// Test_ForwardService_MetricsReportsFailedReadAsInternal verifies that a
// counter read the backend fails is reported as an internal error.
func Test_ForwardService_MetricsReportsFailedReadAsInternal(t *testing.T) {
	svc := forward.NewForwardService(&failingMetricsBackend{})
	request := forwardfb.NewUpdateConfigRequest("test", []*forwardfb.RuleT{{
		VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
		Action:     &forwardfb.ActionT{Target: "port0", Counter: "rule"},
	}})
	_, err := svc.UpdateConfig(t.Context(), fbtest.Receive(request))
	require.NoError(t, err)

	_, err = svc.Metrics()
	require.Equal(t, codes.Internal, status.Code(err))
}

// Test_ForwardService_ConcurrentMetrics_Reads verifies that concurrent metrics reads both reach
// the dataplane counter backend without serializing behind the service lock.
func Test_ForwardService_ConcurrentMetrics_Reads(t *testing.T) {
	backend := &blockingMetricsBackend{
		entered: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	service := forward.NewForwardService(backend)

	var group errgroup.Group
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(backend.release)
		})
	}
	defer func() {
		release()
		require.NoError(t, group.Wait())
	}()

	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(forwardfb.NewUpdateConfigRequest("config", []*forwardfb.RuleT{
		{VlanRanges: []*filterfb.VlanRangeT{{To: 4095}}, Action: &forwardfb.ActionT{Target: "device0", Counter: "to_device0"}},
	})))
	require.NoError(t, err)

	group.Go(func() error {
		_, err := service.Metrics()
		return err
	})

	waitForEntry := func() {
		timer := time.NewTimer(time.Second)
		defer timer.Stop()

		select {
		case <-backend.entered:
		case <-timer.C:
			t.Fatal("timed out waiting for metrics reader")
		}
	}
	waitForEntry()

	group.Go(func() error {
		_, err := service.Metrics()
		return err
	})
	waitForEntry()

	release()
	require.NoError(t, group.Wait())
}

// newNativeService returns a forward service publishing through the real
// backend on an agent of the memory limit.
//
// The agent is attached to a one-worker dataplane that loads the forward
// module.
func newNativeService(t *testing.T, agentMemory datasize.ByteSize) *forward.ForwardService {
	t.Helper()

	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(64 * datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{"forward"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "forward", uint64(agentMemory))
	require.NoError(t, err)
	return forward.NewForwardService(forward.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
}

// Test_ForwardService_UpdateConfig_ReportsRefusalStatuses verifies that an
// update the real backend refuses reports the status of the refusal's kind.
//
// An empty ruleset, an over-long counter name and an unknown mode report an
// invalid argument, exhausted agent memory exhausted resources, and none of
// them publishes the configuration.
func Test_ForwardService_UpdateConfig_ReportsRefusalStatuses(t *testing.T) {
	counted := make([]*forwardfb.RuleT, 8192)
	for idx := range counted {
		counted[idx] = &forwardfb.RuleT{
			VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
			Action:     &forwardfb.ActionT{Target: "port0", Counter: fmt.Sprintf("counter-%d", idx)},
		}
	}

	cases := []struct {
		name        string
		agentMemory datasize.ByteSize
		rules       []*forwardfb.RuleT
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
			rules: []*forwardfb.RuleT{{
				VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
				Action:     &forwardfb.ActionT{Target: "port0", Counter: strings.Repeat("c", 128)},
			}},
			code: codes.InvalidArgument,
		},
		{
			name:        "unknown mode",
			agentMemory: 16 * datasize.MB,
			rules: []*forwardfb.RuleT{{
				VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
				Action:     &forwardfb.ActionT{Target: "port0", Mode: forwardfb.ForwardMode(7)},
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

			_, err := service.UpdateConfig(t.Context(), fbtest.Receive(forwardfb.NewUpdateConfigRequest("forward0", tc.rules)))
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			_, err = service.ShowConfig(t.Context(), fbtest.Receive(forwardfb.NewShowConfigRequest("forward0")))
			require.Equal(t, codes.NotFound, status.Code(err), "a refused update publishes nothing")
		})
	}
}

// Test_Forward_TargetLongerThanDeviceNameRefused verifies that a target one
// byte longer than the longest device name is refused as an invalid argument
// and publishes nothing.
//
// Such a target can never name a device.
func Test_Forward_TargetLongerThanDeviceNameRefused(t *testing.T) {
	svc := forward.NewForwardService(&mockBackend{})

	request := fbtest.Receive(forwardfb.NewUpdateConfigRequest("test", []*forwardfb.RuleT{{
		VlanRanges: []*filterfb.VlanRangeT{{To: 4095}},
		Action: &forwardfb.ActionT{
			Target: strings.Repeat("a", commonfb.MaxDeviceNameLen),
		},
	}}))
	_, err := xgrpc.ValidateUnaryInterceptor()(
		t.Context(), request, &grpc.UnaryServerInfo{},
		func(ctx context.Context, message any) (any, error) {
			return svc.UpdateConfig(ctx, message.(*forwardfb.UpdateConfigRequest))
		},
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = svc.ShowConfig(t.Context(), fbtest.Receive(forwardfb.NewShowConfigRequest("test")))
	require.Equal(t, codes.NotFound, status.Code(err))
}
