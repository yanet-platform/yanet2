package forward

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
)

// metricsSource provides the module's metrics, filtered by tags.
type metricsSource interface {
	Metrics(tags ...metrics.Label) ([]metrics.Sample, error)
}

// MetricsService exposes Forward module per-rule metrics over its own gRPC service.
type MetricsService struct {
	forwardpb.UnimplementedMetricsServiceServer

	source metricsSource
}

// NewMetricsService creates a MetricsService backed by source.
func NewMetricsService(source metricsSource) *MetricsService {
	return &MetricsService{source: source}
}

// GetMetrics returns a snapshot of Forward per-rule metrics matching the
// request's tags.
func (m *MetricsService) GetMetrics(ctx context.Context, req *commonpb.GetMetricsRequest) (*commonpb.GetMetricsResponse, error) {
	all, err := m.source.Metrics(commonpb.MetricTagsFromProto(req.GetTags())...)
	if err != nil {
		return nil, err
	}

	return &commonpb.GetMetricsResponse{Metrics: commonpb.MetricSamplesToProto(all)}, nil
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
// read.
func (m *ForwardService) collectDataplaneMetrics(tags []metrics.Label) ([]metrics.Sample, error) {
	result := make([]metrics.Sample, 0)
	for _, configName := range m.core.List() {
		// A config deleted since the listing has no counters to read.
		ruleSet, ok := m.core.Get(configName)
		if !ok {
			continue
		}
		names, read := metrics.Query(tags, metrics.WithEntryCounters(ruleCounterNames(ruleSet.Rules)))
		if !read {
			continue
		}

		counters, err := m.backend.ModuleCounters(configName, names)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to read counters of config %q: %v", configName, err)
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

func ruleCounterNames(rules []*forwardpb.Rule) []string {
	seen := make(map[string]struct{}, len(rules))
	names := make([]string, 0, len(rules))
	for _, rule := range rules {
		name := rule.Action.Counter
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}

	return names
}
