package route

import (
	"context"
	"fmt"
	"maps"
	"slices"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	routepb "github.com/yanet-platform/yanet2/modules/route/controlplane/routepb/v1"
)

// metricsSource provides the module's metrics, filtered by tags.
type metricsSource interface {
	Metrics(tags ...metrics.Label) ([]metrics.Sample, error)
}

// MetricsService exposes route module metrics over its own gRPC service.
type MetricsService struct {
	routepb.UnimplementedMetricsServiceServer

	source metricsSource
}

// NewMetricsService creates a MetricsService backed by source.
func NewMetricsService(source metricsSource) *MetricsService {
	return &MetricsService{source: source}
}

// GetMetrics returns a snapshot of route module metrics matching the
// request's tags.
func (m *MetricsService) GetMetrics(ctx context.Context, req *commonpb.GetMetricsRequest) (*commonpb.GetMetricsResponse, error) {
	all, err := m.source.Metrics(commonpb.MetricTagsFromProto(req.GetTags())...)
	if err != nil {
		return nil, err
	}

	return &commonpb.GetMetricsResponse{Metrics: commonpb.MetricSamplesToProto(all)}, nil
}

// counterMapping projects one route dataplane counter onto the metric family
// that carries it.
type counterMapping struct {
	// Metric is the emitted metric family, without the _packets or
	// _bytes suffix.
	Metric string
	// Reason names the drop cause behind the counter.
	//
	// Empty for families that carry no reason label.
	Reason string
	// Family is the address family the counter observes.
	Family string
}

// counterMappings is the control plane's half of the counter contract with
// the route dataplane.
//
// Every counter the dataplane registers is spelled out here exactly once,
// so the table doubles as the documentation of what each series means. A
// counter missing from the table is never requested and never exported.
var counterMappings = map[string]counterMapping{
	"route_forwarded_v4": {Metric: "route_forwarded", Family: "v4"},
	"route_forwarded_v6": {Metric: "route_forwarded", Family: "v6"},

	"route_drop_no_route_v4": {Metric: "route_drop", Reason: "no_route", Family: "v4"},
	"route_drop_no_route_v6": {Metric: "route_drop", Reason: "no_route", Family: "v6"},

	"route_drop_ttl_expired_v4": {Metric: "route_drop", Reason: "ttl_expired", Family: "v4"},
	"route_drop_ttl_expired_v6": {Metric: "route_drop", Reason: "ttl_expired", Family: "v6"},

	// The ethertype is not IP, so the drop has no address family to
	// report.
	"route_drop_non_ip": {Metric: "route_drop", Reason: "non_ip", Family: "unknown"},

	"route_drop_empty_route_list_v4": {Metric: "route_drop", Reason: "empty_route_list", Family: "v4"},
	"route_drop_empty_route_list_v6": {Metric: "route_drop", Reason: "empty_route_list", Family: "v6"},

	"route_drop_device_unresolved_v4": {Metric: "route_drop", Reason: "device_unresolved", Family: "v4"},
	"route_drop_device_unresolved_v6": {Metric: "route_drop", Reason: "device_unresolved", Family: "v6"},
}

// counterNames is the counter query sent to the dataplane, sorted so the
// request is stable across scrapes.
var counterNames = slices.Sorted(maps.Keys(counterMappings))

// collectNexthopMetrics gathers packet and byte counters for every
// per-nexthop counter reachable through any applied config.
//
// A "counter" tag is pushed down into the dataplane counter read, so
// counters excluded by tags are never read from shared memory, and an
// exact tag naming anything outside a config's own reachable names leaves
// that config with nothing to read — a module-level or foreign-config
// counter can never surface under this family.
func (m *RouteService) collectNexthopMetrics(tags []metrics.Label) ([]metrics.Sample, error) {
	result := make([]metrics.Sample, 0)
	for _, configName := range m.configs.Names() {
		entry, ok := m.configs.Get(configName)
		if !ok {
			continue
		}
		names, ok := metrics.Query(tags, metrics.WithEntryCounters(entry.NexthopCounterNames))
		if !ok {
			continue
		}

		counters, err := m.backend.NexthopCounters(configName, names)
		if err != nil {
			return nil, fmt.Errorf("read nexthop counters of config %q: %w", configName, err)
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
				metrics.NewCounterSample("route_nexthop_packets", packets, labels...),
				metrics.NewCounterSample("route_nexthop_bytes", bytes, labels...),
			)
		}
	}

	return result, nil
}

// collectDataplaneMetrics gathers the module-level packet and byte counters
// of every config, summed across worker instances.
//
// A "counter" tag is pushed down into the dataplane counter read, so
// counters excluded by tags are never read from shared memory. Untagged,
// every known counter is emitted even when it reads zero. A series that
// disappears and reappears breaks rate() in Prometheus, and the empty
// route list counters are invariant canaries expected to read zero
// forever, which only works if they are visible.
func (m *RouteService) collectDataplaneMetrics(tags []metrics.Label) ([]metrics.Sample, error) {
	names, read := metrics.Query(tags, metrics.WithStructuralCounters(counterNames))
	if !read {
		return []metrics.Sample{}, nil
	}

	result := make([]metrics.Sample, 0)
	for _, configName := range m.configs.Names() {
		counters, err := m.backend.ModuleCounters(configName, names)
		if err != nil {
			return nil, fmt.Errorf("read counters of config %q: %w", configName, err)
		}
		for _, counter := range counters {
			mapping, ok := counterMappings[counter.Name]
			if !ok {
				continue
			}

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
				{Name: "family", Value: mapping.Family},
			}
			if mapping.Reason != "" {
				labels = append(labels, metrics.Label{Name: "reason", Value: mapping.Reason})
			}

			result = append(result,
				metrics.NewCounterSample(mapping.Metric+"_packets", packets, labels...),
				metrics.NewCounterSample(mapping.Metric+"_bytes", bytes, labels...),
			)
		}
	}

	return result, nil
}
