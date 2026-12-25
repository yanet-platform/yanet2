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

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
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

// TestShowConfigUnknownConfig verifies that ShowConfig reports NotFound for
// a config name that was never applied.
func TestShowConfigUnknownConfig(t *testing.T) {
	svc := forward.NewForwardService(&mockBackend{})

	_, err := svc.ShowConfig(t.Context(), &forwardpb.ShowConfigRequest{Name: "missing"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestDeleteConfigUnknownConfig verifies that DeleteConfig reports NotFound
// for a config name that was never applied.
func TestDeleteConfigUnknownConfig(t *testing.T) {
	svc := forward.NewForwardService(&mockBackend{})

	_, err := svc.DeleteConfig(t.Context(), &forwardpb.DeleteConfigRequest{Name: "missing"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestShowConfigEmptyRules verifies that ShowConfig succeeds with an empty
// rule list for a config that was applied without rules.
func TestShowConfigEmptyRules(t *testing.T) {
	svc := forward.NewForwardService(&mockBackend{})

	_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{Name: "empty"})
	require.NoError(t, err)

	response, err := svc.ShowConfig(t.Context(), &forwardpb.ShowConfigRequest{Name: "empty"})
	require.NoError(t, err)
	require.Empty(t, response.GetRules())
}

// TestUpdateConfigMaterializesEmptyCounter verifies that a rule with an
// empty counter and a non-empty target is materialised to "to_" + target
// both in the rules handed to the backend and in what ShowConfig returns
// afterward.
func TestUpdateConfigMaterializesEmptyCounter(t *testing.T) {
	backend := &recordingBackend{}
	svc := forward.NewForwardService(backend)

	_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
		Name: "config",
		Rules: []*forwardpb.Rule{
			{
				VlanRanges: []*filterpb.VlanRange{{To: 4095}},
				Action:     &forwardpb.Action{Target: "device0"},
			},
		},
	})
	require.NoError(t, err)

	require.Len(t, backend.rules, 1)
	require.Equal(t, "to_device0", backend.rules[0].Counter)

	response, err := svc.ShowConfig(t.Context(), &forwardpb.ShowConfigRequest{Name: "config"})
	require.NoError(t, err)
	require.Len(t, response.GetRules(), 1)
	require.Equal(t, "to_device0", response.GetRules()[0].GetAction().GetCounter())
}

// TestUpdateConfigKeepsNonEmptyCounter verifies that a rule with a
// non-empty counter is passed through verbatim, unmaterialised.
func TestUpdateConfigKeepsNonEmptyCounter(t *testing.T) {
	backend := &recordingBackend{}
	svc := forward.NewForwardService(backend)

	_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
		Name: "config",
		Rules: []*forwardpb.Rule{
			{
				VlanRanges: []*filterpb.VlanRange{{To: 4095}},
				Action:     &forwardpb.Action{Target: "device0", Counter: "custom"},
			},
		},
	})
	require.NoError(t, err)

	require.Len(t, backend.rules, 1)
	require.Equal(t, "custom", backend.rules[0].Counter)

	response, err := svc.ShowConfig(t.Context(), &forwardpb.ShowConfigRequest{Name: "config"})
	require.NoError(t, err)
	require.Equal(t, "custom", response.GetRules()[0].GetAction().GetCounter())
}

// TestUpdateConfigEmptyCounterEmptyTarget verifies the degenerate case: a
// rule with both an empty counter and an empty target materialises to
// "to_" rather than being rejected.
func TestUpdateConfigEmptyCounterEmptyTarget(t *testing.T) {
	backend := &recordingBackend{}
	svc := forward.NewForwardService(backend)

	_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
		Name: "config",
		Rules: []*forwardpb.Rule{
			{
				VlanRanges: []*filterpb.VlanRange{{To: 4095}},
				Action:     &forwardpb.Action{},
			},
		},
	})
	require.NoError(t, err)

	require.Len(t, backend.rules, 1)
	require.Equal(t, "to_", backend.rules[0].Counter)

	response, err := svc.ShowConfig(t.Context(), &forwardpb.ShowConfigRequest{Name: "config"})
	require.NoError(t, err)
	require.Equal(t, "to_", response.GetRules()[0].GetAction().GetCounter())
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

// TestUpdateConfigRejectsOutOfClassMasks verifies that UpdateConfig
// enforces the filter compiler's mask classes on the network lists.
//
// A non-contiguous IPv4 mask and an IPv6 mask with a hole inside a
// 64-bit half are both rejected.
func TestUpdateConfigRejectsOutOfClassMasks(t *testing.T) {
	tests := []struct {
		name string
		rule *forwardpb.Rule
	}{
		{
			name: "non-contiguous IPv4 source mask",
			rule: &forwardpb.Rule{
				VlanRanges: []*filterpb.VlanRange{{To: 4095}},
				Action:     &forwardpb.Action{Target: "device0"},
				Sources4:   []*commonpb.IPv4Network{v4net("192.0.2.0/255.0.255.0")},
			},
		},
		{
			name: "IPv6 destination mask with a hole inside a half",
			rule: &forwardpb.Rule{
				VlanRanges:    []*filterpb.VlanRange{{To: 4095}},
				Action:        &forwardpb.Action{Target: "device0"},
				Destinations6: []*commonpb.IPv6Network{v6net("2001:db8::/ffff:0:ffff::")},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := forward.NewForwardService(&mockBackend{})

			_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
				Name:  "config",
				Rules: []*forwardpb.Rule{tt.rule},
			})
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

// TestUpdateConfigAcceptsV6MaskHoleAtHalfBoundary verifies that an IPv6
// mask with its hole exactly at the /64 boundary reaches the backend.
func TestUpdateConfigAcceptsV6MaskHoleAtHalfBoundary(t *testing.T) {
	backend := &recordingBackend{}
	svc := forward.NewForwardService(backend)

	const network = "2001:db8::/ffff:ffff:ffff:0:ffff::"

	_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
		Name: "config",
		Rules: []*forwardpb.Rule{
			{
				VlanRanges: []*filterpb.VlanRange{{To: 4095}},
				Action:     &forwardpb.Action{Target: "device0"},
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
	svc := forward.NewForwardService(backend)

	_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
		Name: "config",
		Rules: []*forwardpb.Rule{
			{
				VlanRanges:    []*filterpb.VlanRange{{To: 4095}},
				Action:        &forwardpb.Action{Target: "device0"},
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

// TestMetricsExactTagNeverReadsForeignCounter verifies that an exact
// "counter" tag naming a counter outside a config's own rule set never
// reaches the dataplane read, so a generic per-module counter such as "rx"
// can never surface mislabeled under the forward_rule_* family.
func TestMetricsExactTagNeverReadsForeignCounter(t *testing.T) {
	backend := &counterQueryBackend{}
	svc := forward.NewForwardService(backend)

	_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
		Name: "config",
		Rules: []*forwardpb.Rule{
			{VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Action: &forwardpb.Action{Target: "device0", Counter: "to_device0"}},
		},
	})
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
	_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
		Name:  "test",
		Rules: []*forwardpb.Rule{{VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Action: &forwardpb.Action{Target: "port0", Counter: "rule"}}},
	})
	require.NoError(t, err)

	_, err = svc.Metrics()
	require.Equal(t, codes.Internal, status.Code(err))
}

// TestConcurrentMetricsReads verifies that concurrent metrics reads both reach
// the dataplane counter backend without serializing behind the service lock.
func TestConcurrentMetricsReads(t *testing.T) {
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

	_, err := service.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
		Name: "config",
		Rules: []*forwardpb.Rule{
			{VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Action: &forwardpb.Action{Target: "device0", Counter: "to_device0"}},
		},
	})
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
	counted := make([]*forwardpb.Rule, 8192)
	for idx := range counted {
		counted[idx] = &forwardpb.Rule{VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Action: &forwardpb.Action{Target: "port0", Counter: fmt.Sprintf("counter-%d", idx)}}
	}

	cases := []struct {
		name        string
		agentMemory datasize.ByteSize
		rules       []*forwardpb.Rule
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
			rules:       []*forwardpb.Rule{{VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Action: &forwardpb.Action{Target: "port0", Counter: strings.Repeat("c", 128)}}},
			code:        codes.InvalidArgument,
		},
		{
			name:        "unknown mode",
			agentMemory: 16 * datasize.MB,
			rules:       []*forwardpb.Rule{{VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Action: &forwardpb.Action{Target: "port0", Mode: forwardpb.ForwardMode(7)}}},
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

			_, err := service.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{Name: "forward0", Rules: tc.rules})
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			_, err = service.ShowConfig(t.Context(), &forwardpb.ShowConfigRequest{Name: "forward0"})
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

	request := &forwardpb.UpdateConfigRequest{
		Name: "test",
		Rules: []*forwardpb.Rule{{
			VlanRanges: []*filterpb.VlanRange{{To: 4095}},
			Action: &forwardpb.Action{
				Target: strings.Repeat("a", commonpb.MaxDeviceNameLen),
			},
		}},
	}
	_, err := xgrpc.ValidateUnaryInterceptor()(t.Context(), request, &grpc.UnaryServerInfo{}, func(ctx context.Context, message any) (any, error) {
		return svc.UpdateConfig(ctx, message.(*forwardpb.UpdateConfigRequest))
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = svc.ShowConfig(t.Context(), &forwardpb.ShowConfigRequest{Name: "test"})
	require.Equal(t, codes.NotFound, status.Code(err))
}
