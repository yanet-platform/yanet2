package operator

import (
	"context"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

var reconcilerMetricStates = []ReconcilerState{
	ReconcilerStateIdle,
	ReconcilerStateApplying,
	ReconcilerStateSleeping,
}

const reconcilerMetricStateUnknown ReconcilerState = -1

// MetricsCollector exposes operator metrics to a metrics service.
type MetricsCollector interface {
	Collect() []metrics.Sample
}

func makeMetricName(prefix, suffix string) string {
	if prefix == "" {
		return suffix
	}
	return prefix + "_" + suffix
}

// ReconcilerMetrics records the standard reconcile lifecycle metrics.
type ReconcilerMetrics struct {
	prefix string
	labels []metrics.Label

	total  metrics.Counter
	errors metrics.Counter

	backoffSeconds metrics.Gauge
	state          atomic.Int32
}

// NewReconcilerMetrics constructs a collector and observer for the standard
// reconcile lifecycle metric families.
func NewReconcilerMetrics(
	prefix string,
	labels ...metrics.Label,
) *ReconcilerMetrics {
	collector := &ReconcilerMetrics{
		prefix: prefix,
		labels: labels,
	}
	collector.OnStateChanged(reconcilerMetricStateUnknown)
	return collector
}

// OnReconcileCompleted records one reconcile attempt and whether it failed.
func (m *ReconcilerMetrics) OnReconcileCompleted(err error) {
	m.total.Inc()
	if err != nil {
		m.errors.Inc()
	}
}

// OnBackoffScheduled records the delay before the next reconcile attempt.
func (m *ReconcilerMetrics) OnBackoffScheduled(delay time.Duration) {
	m.backoffSeconds.Store(delay.Seconds())
}

// OnBackoffReset clears the retry delay after reconciliation recovers.
func (m *ReconcilerMetrics) OnBackoffReset() {
	m.backoffSeconds.Store(0)
}

// OnStateChanged records the reconcile loop's current lifecycle state.
func (m *ReconcilerMetrics) OnStateChanged(state ReconcilerState) {
	m.state.Store(int32(state))
}

func (m *ReconcilerMetrics) Collect() []metrics.Sample {
	// Load errors first because updates publish the attempt first. This keeps
	// a concurrent snapshot from reporting more errors than attempts.
	errors := m.errors.Load()
	total := m.total.Load()
	metricList := []metrics.Sample{
		metrics.NewCounterSample(
			makeMetricName(m.prefix, "reconcile_total"),
			total,
			m.labels...,
		),
		metrics.NewCounterSample(
			makeMetricName(m.prefix, "reconcile_errors_total"),
			errors,
			m.labels...,
		),
		metrics.NewGaugeSample(
			makeMetricName(m.prefix, "backoff_seconds"),
			m.backoffSeconds.Load(),
			m.labels...,
		),
	}

	currentState := ReconcilerState(m.state.Load())
	for _, state := range reconcilerMetricStates {
		value := 0.0
		if state == currentState {
			value = 1
		}
		labels := make([]metrics.Label, 0, len(m.labels)+1)
		labels = append(labels, m.labels...)
		labels = append(labels, metrics.Label{Name: "state", Value: reconcilerStateName(state)})
		metricList = append(metricList, metrics.NewGaugeSample(
			makeMetricName(m.prefix, "state"),
			value,
			labels...,
		))
	}

	return metricList
}

// MetricsConfig names the metrics an operator serves.
type MetricsConfig struct {
	// Name scopes the metrics service, see MetricsServiceName.
	Name string
	// Prefix starts the name of every reconcile and gateway apply family.
	Prefix string
	// Labels go on every reconcile and gateway apply series.
	Labels []metrics.Label
}

// applyDurationBounds are the histogram bucket upper bounds, in seconds, of
// the apply duration of one gateway.
var applyDurationBounds = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

// applyMetrics records the outcomes of applying the desired state to one
// gateway.
type applyMetrics struct {
	prefix string
	labels []metrics.Label

	total    metrics.Counter
	errors   metrics.Counter
	duration *metrics.Histogram
}

// newApplyMetrics constructs a collector for apply outcomes.
func newApplyMetrics(prefix string, labels ...metrics.Label) *applyMetrics {
	return &applyMetrics{
		prefix:   prefix,
		labels:   labels,
		duration: metrics.NewHistogram(applyDurationBounds),
	}
}

// Observe records one apply, how long it took and whether it failed.
func (m *applyMetrics) Observe(duration time.Duration, err error) {
	m.total.Inc()
	if err != nil {
		m.errors.Inc()
	}
	m.duration.Observe(duration.Seconds())
}

func (m *applyMetrics) Collect() []metrics.Sample {
	// Load errors first because updates publish the attempt first. This keeps
	// a concurrent snapshot from reporting more errors than attempts.
	errors := m.errors.Load()
	total := m.total.Load()
	return []metrics.Sample{
		metrics.NewCounterSample(
			makeMetricName(m.prefix, "apply_total"),
			total,
			m.labels...,
		),
		metrics.NewCounterSample(
			makeMetricName(m.prefix, "apply_errors_total"),
			errors,
			m.labels...,
		),
		metrics.NewHistogramSample(
			makeMetricName(m.prefix, "apply_duration_seconds"),
			m.duration.Snapshot(),
			m.labels...,
		),
	}
}

func reconcilerStateName(state ReconcilerState) string {
	switch state {
	case ReconcilerStateIdle:
		return "idle"
	case ReconcilerStateApplying:
		return "applying"
	case ReconcilerStateSleeping:
		return "sleeping"
	default:
		return "unknown"
	}
}

type metricsService struct {
	ynpb.UnimplementedMetricsServiceServer

	collectors []MetricsCollector
}

// GetMetrics returns the operator metrics matching every requested tag.
func (m *metricsService) GetMetrics(
	ctx context.Context,
	req *commonpb.GetMetricsRequest,
) (*commonpb.GetMetricsResponse, error) {
	batches := make([][]metrics.Sample, 0, len(m.collectors))
	for _, collector := range m.collectors {
		batches = append(batches, collector.Collect())
	}

	tags := commonpb.MetricTagsFromProto(req.GetTags())
	return &commonpb.GetMetricsResponse{
		Metrics: commonpb.MetricSamplesToProtoBatches(batches, tags),
	}, nil
}

// NewMetricsServiceRegistrar returns a registrar for the shared metrics
// contract under an operator instance name.
func NewMetricsServiceRegistrar(name string, collectors ...MetricsCollector) ServiceRegistrar {
	return func(server *grpc.Server) string {
		desc := ynpb.MetricsService_ServiceDesc
		desc.ServiceName = MetricsServiceName(name)
		server.RegisterService(&desc, &metricsService{collectors: collectors})
		return desc.ServiceName
	}
}

// MetricsServiceName returns the gRPC service name under which the named
// operator reports metrics through a gateway.
func MetricsServiceName(name string) string {
	return "operators." + name + ".operatorpb.v1.MetricsService"
}
