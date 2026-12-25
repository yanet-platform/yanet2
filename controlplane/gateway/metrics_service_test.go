package gateway_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/common/metricsfb/metricstest"
	metricsfb "github.com/yanet-platform/yanet2/common/metricsfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

const largeCounter uint64 = 1<<53 + 1

// bothScopes reports instance and port series from the same gateway service.
type bothScopes struct{}

func (bothScopes) Name() string                   { return "both-scopes" }
func (bothScopes) Endpoint() string               { return "" }
func (bothScopes) ServicesNames() []string        { return nil }
func (bothScopes) RegisterService(_ *grpc.Server) {}

func (bothScopes) Collect() []metrics.Sample {
	return []metrics.Sample{
		metrics.NewHistogramSample(
			"worker_rx_bursts",
			[]metrics.BucketSnapshot{
				{UpperBound: 1, Count: largeCounter},
				{UpperBound: math.Inf(1), Count: 2},
			},
			metrics.Label{Name: "worker_idx", Value: "3"},
			metrics.Label{Name: "core_id", Value: "7"},
		),
	}
}

func (bothScopes) CollectPortMetrics() []metrics.Sample {
	return []metrics.Sample{
		metrics.NewCounterSample("port_counter_value", largeCounter, metrics.Label{Name: "port_name", Value: "port0"}),
	}
}

// scopedMetrics keeps separate instance and port batches for service tests.
type scopedMetrics struct {
	metrics []metrics.Sample
	ports   []metrics.Sample
}

func (m scopedMetrics) Collect() []metrics.Sample {
	return m.metrics
}

func (m scopedMetrics) CollectPortMetrics() []metrics.Sample {
	return m.ports
}

// Test_NewGateway_PortMetricsServiceReachable verifies that the gateway
// advertises port metrics and preserves exact counts and filters over gRPC.
func Test_NewGateway_PortMetricsServiceReachable(t *testing.T) {
	t.Parallel()

	listener := NewTestListener(t)
	gw, err := gateway.NewGateway(
		gateway.DefaultConfig(),
		gateway.WithListener(listener),
		gateway.WithBuiltinService(bothScopes{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})

	conn, err := grpc.NewClient(
		listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	registered := ynpb.NewGatewayClient(conn)
	kinds := map[string]ynpb.BackendKind{}
	require.Eventually(t, func() bool {
		response, listErr := registered.ListServices(t.Context(), &ynpb.ListServicesRequest{})
		if listErr != nil {
			return false
		}

		kinds = map[string]ynpb.BackendKind{}
		for _, entry := range response.GetServices() {
			kinds[entry.GetBackend().GetName()] = entry.GetKind()
		}

		_, seen := kinds[ynfb.PortMetricsService_ServiceDesc.ServiceName]
		return seen
	}, 5*time.Second, 50*time.Millisecond, "gateway did not register the port metrics service")

	require.Equal(
		t,
		ynpb.BackendKind_BACKEND_KIND_BUILTIN,
		kinds[ynfb.PortMetricsService_ServiceDesc.ServiceName],
	)

	require.NotContains(t, kinds, "controlplane.ynpb.v1.MetricsService")
	require.NotContains(t, kinds, "controlplane.ynpb.v1.PortMetricsService")

	callCtx, callCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer callCancel()

	response, err := ynfb.NewPortMetricsServiceClient(conn).GetMetrics(
		callCtx, metricsfb.NewRequest(),
	)
	require.NoError(t, err)
	got := metricstest.Samples(response)
	require.Equal(t, []string{"port_counter_value"}, metricNames(got))
	require.Equal(t, largeCounter, got[0].Counter)

	client := ynfb.NewMetricsServiceClient(conn)
	tags := []metrics.Label{{Name: "worker_idx", Value: "3"}, {Name: "core_id", Value: "*"}}
	response, err = client.GetMetrics(callCtx, metricsfb.NewRequest(tags...))
	require.NoError(t, err)
	got = metricstest.Samples(response)
	require.Equal(t, []string{"worker_rx_bursts"}, metricNames(got))
	histogram := got[0].Histogram
	require.NotNil(t, histogram)
	require.Len(t, histogram, 2)
	require.Equal(t, 1.0, histogram[0].UpperBound)
	require.Equal(t, largeCounter, histogram[0].Count)
	require.Equal(t, uint64(2), histogram[1].Count)
	require.True(t, math.IsInf(histogram[1].UpperBound, 1))

	tags = append(tags, metrics.Label{Name: "worker_idx", Value: "4"})
	response, err = client.GetMetrics(callCtx, metricsfb.NewRequest(tags...))
	require.NoError(t, err)
	require.Zero(t, response.MetricsLength())
}

// Test_MetricsServices_GetMetrics_MultipleCollectorsFilter verifies that
// filtering preserves batch order and leaves collector-owned slices untouched.
func Test_MetricsServices_GetMetrics_MultipleCollectorsFilter(t *testing.T) {
	first := scopedMetrics{
		metrics: []metrics.Sample{
			metrics.NewCounterSample(
				"first_dropped", 2, metrics.Label{Name: "scope", Value: "drop"},
			),
			metrics.NewCounterSample(
				"first_kept", 1, metrics.Label{Name: "scope", Value: "keep"},
			),
		},
		ports: []metrics.Sample{
			metrics.NewCounterSample(
				"port_first_dropped", 6, metrics.Label{Name: "scope", Value: "drop"},
			),
			metrics.NewCounterSample(
				"port_first_kept", 3, metrics.Label{Name: "scope", Value: "keep"},
			),
		},
	}
	second := scopedMetrics{
		metrics: []metrics.Sample{
			metrics.NewGaugeSample(
				"second_kept", 4, metrics.Label{Name: "scope", Value: "keep"},
			),
		},
		ports: []metrics.Sample{
			metrics.NewCounterSample(
				"port_second_kept", 5, metrics.Label{Name: "scope", Value: "keep"},
			),
		},
	}
	request := fbtest.Receive(metricsfb.NewRequest(metrics.Label{Name: "scope", Value: "keep"}))

	service := gateway.NewMetricsService(first, scopedMetrics{}, second)
	response, err := service.GetMetrics(t.Context(), request)
	require.NoError(t, err)
	got := metricstest.Samples(fbtest.Receive(response))
	require.Len(t, got, 2)
	require.Equal(t, []string{"first_kept", "second_kept"}, metricNames(got))
	require.Equal(t, uint64(1), got[0].Counter)
	require.Equal(t, 4.0, got[1].Gauge)
	require.Equal(t, "first_dropped", first.metrics[0].Name)
	require.Equal(t, "first_kept", first.metrics[1].Name)
	require.Equal(t, "second_kept", second.metrics[0].Name)
	emptyResponse, err := gateway.NewMetricsService(scopedMetrics{}).GetMetrics(
		t.Context(), request,
	)
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(emptyResponse).MetricsLength())

	portService := gateway.NewPortMetricsService(first, scopedMetrics{}, second)
	response, err = portService.GetMetrics(t.Context(), request)
	require.NoError(t, err)
	got = metricstest.Samples(fbtest.Receive(response))
	require.Len(t, got, 2)
	require.Equal(
		t,
		[]string{"port_first_kept", "port_second_kept"},
		metricNames(got),
	)
	require.Equal(t, uint64(3), got[0].Counter)
	require.Equal(t, uint64(5), got[1].Counter)
	require.Equal(t, "port_first_dropped", first.ports[0].Name)
	require.Equal(t, "port_first_kept", first.ports[1].Name)
	require.Equal(t, "port_second_kept", second.ports[0].Name)
}

// metricNames returns the name of each metric in order, so a response is
// compared by the families it carries rather than by value.
func metricNames(metrics []metrics.Sample) []string {
	names := make([]string, 0, len(metrics))
	for _, metric := range metrics {
		names = append(names, metric.Name)
	}
	return names
}
