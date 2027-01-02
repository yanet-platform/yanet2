package forward

import (
	"context"

	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	metricsfb "github.com/yanet-platform/yanet2/common/metricsfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/crud"
)

// metricsSource provides the module's metrics, filtered by tags.
type metricsSource interface {
	Metrics(tags ...metrics.Label) ([]metrics.Sample, error)
}

// MetricsService exposes Forward module per-rule metrics over its own gRPC service.
type MetricsService struct {
	source metricsSource
}

// NewMetricsService creates a MetricsService backed by source.
func NewMetricsService(source metricsSource) *MetricsService {
	return &MetricsService{source: source}
}

// GetMetrics returns a snapshot of Forward per-rule metrics matching the
// request's tags.
func (m *MetricsService) GetMetrics(
	ctx context.Context,
	req *metricsfb.GetMetricsRequest,
) (*xgrpc.FlatBuffer[metricsfb.GetMetricsResponse], error) {
	all, err := m.source.Metrics(req.Predicates()...)
	if err != nil {
		return nil, err
	}

	return metricsfb.Encode(nil, all)
}

// Metrics returns Forward per-rule metrics matching tags, collected from the
// dataplane.
func (m *ForwardService) Metrics(tags ...metrics.Label) ([]metrics.Sample, error) {
	all, err := m.collectDataplaneMetrics(tags)
	if err != nil {
		return nil, err
	}
	return metrics.Filter(all, tags), nil
}

// collectDataplaneMetrics gathers packet and byte counters for all configured
// Forward dataplane rules.
//
// A "counter" tag is pushed down into the dataplane counter read, so
// per-rule counters excluded by tags are never read from shared memory.
// Forward has no structural (non-per-rule) counters, so an exact tag
// naming anything outside a config's own rule set — including a generic
// per-module counter such as "rx" — leaves that config with nothing to
// read. Tags no counter name can satisfy read no config at all.
func (m *ForwardService) collectDataplaneMetrics(tags []metrics.Label) ([]metrics.Sample, error) {
	if _, read := metrics.Query(tags, metrics.WithUnknownEntryCounters()); !read {
		return []metrics.Sample{}, nil
	}

	result := make([]metrics.Sample, 0)
	for _, configName := range m.core.List() {
		counters, err := m.backend.RuleCounters(configName, tags)
		if err != nil {
			return nil, status.Errorf(crud.ReadCode(err), "failed to read counters of config %q: %v", configName, err)
		}
		for _, counter := range counters {
			var packets, bytes uint64
			for _, instance := range counter.Values {
				if len(instance) > 0 {
					packets += instance[0]
				}
				if len(instance) > 1 {
					bytes += instance[1]
				}
			}

			labels := []metrics.Label{
				{Name: "config", Value: configName},
				{Name: "device", Value: counter.Device},
				{Name: "pipeline", Value: counter.Pipeline},
				{Name: "function", Value: counter.Function},
				{Name: "chain", Value: counter.Chain},
				{Name: "counter", Value: counter.Name},
			}

			result = append(result,
				metrics.NewCounterSample("forward_rule_packets", packets, labels...),
				metrics.NewCounterSample("forward_rule_bytes", bytes, labels...),
			)
		}
	}

	return result, nil
}
