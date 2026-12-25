package acl

import (
	"context"
	"errors"
	"iter"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// metricsSource provides the module's metrics, filtered by tags.
type metricsSource interface {
	Metrics(ctx context.Context, tags ...metrics.Label) ([]metrics.Sample, error)
	RuleCounters(ctx context.Context, selector RulePosition) (iter.Seq[RuleCounter], error)
}

type moduleCounterReader interface {
	ModuleCounters(generation *zone.Generation, position zone.ModulePosition, counterNames []string) ([]zone.Counter, error)
}

type countersByTagsReader interface {
	CountersByTags(generation *zone.Generation, tags []zone.CounterTag) ([]zone.CounterGroup, error)
}

// MetricsService exposes ACL module metrics over its own gRPC service.
type MetricsService struct {
	aclpb.UnimplementedMetricsServiceServer

	source metricsSource
}

// NewMetricsService creates a MetricsService backed by source.
func NewMetricsService(source metricsSource) *MetricsService {
	return &MetricsService{source: source}
}

// GetMetrics returns a snapshot of ACL module metrics matching the
// request's tags.
func (m *MetricsService) GetMetrics(ctx context.Context, req *commonpb.GetMetricsRequest) (*commonpb.GetMetricsResponse, error) {
	all, err := m.source.Metrics(ctx, commonpb.MetricTagsFromProto(req.GetTags())...)
	if err != nil {
		return nil, err
	}

	return &commonpb.GetMetricsResponse{Metrics: commonpb.MetricSamplesToProto(all)}, nil
}

// GetMetricsRules returns the per-rule counter metrics GetMetrics leaves out.
func (m *MetricsService) GetMetricsRules(ctx context.Context, req *aclpb.GetMetricsRulesRequest) (*commonpb.GetMetricsResponse, error) {
	counters, err := m.source.RuleCounters(ctx, RulePosition{
		Config:   req.GetConfig(),
		Device:   req.GetDevice(),
		Pipeline: req.GetPipeline(),
		Function: req.GetFunction(),
		Chain:    req.GetChain(),
	})
	if err != nil {
		return nil, err
	}

	var previous *RulePosition
	var base [5]*commonpb.Label
	result := make([]*commonpb.Metric, 0)
	for counter := range counters {
		// Rules in a group share five labels. The packets and bytes
		// series for one rule also share the counter label.
		position := counter.Position
		if position != previous {
			base = [...]*commonpb.Label{
				{Name: "config", Value: position.Config},
				{Name: "device", Value: position.Device},
				{Name: "pipeline", Value: position.Pipeline},
				{Name: "function", Value: position.Function},
				{Name: "chain", Value: position.Chain},
			}
			previous = position
		}
		labels := make([]*commonpb.Label, len(base)+1)
		copy(labels, base[:])
		labels[len(base)] = &commonpb.Label{Name: "counter", Value: counter.Name}
		result = append(result,
			&commonpb.Metric{
				Name: "acl_rule_packets", Labels: labels,
				Value: &commonpb.Metric_Counter{Counter: counter.Packets},
			},
			&commonpb.Metric{
				Name: "acl_rule_bytes", Labels: labels,
				Value: &commonpb.Metric_Counter{Counter: counter.Bytes},
			},
		)
	}
	return &commonpb.GetMetricsResponse{Metrics: result}, nil
}

// aclStructuralCounters lists the fixed ACL counters whose metrics carry no
// "counter" label: the counters every module registers, then the ones
// every ACL configuration registers.
//
// Each MUST have a named case in the switch of collectDataplaneMetrics.
// A per-rule counter is anything not in this set; the metrics read keeps
// only these names, so per-rule counters are never read for metrics.
var aclStructuralCounters = slices.Concat(
	[]string{"rx", "tx", "drop", "reschedule"},
	moduleCounterNames(),
)

// moduleCounterNames returns the names of the counters every ACL
// configuration registers.
func moduleCounterNames() []string {
	names := make([]string, 0, len(aclshm.ModuleCounters))
	for _, counter := range aclshm.ModuleCounters {
		names = append(names, counter.Name)
	}
	return names
}

// Metrics returns structural counters, compilation statistics and gRPC
// call metrics matching all requested tags.
//
// Concurrent scrapes share the read of per-position counters and filter
// the result independently. Packet and byte series with both totals at
// zero are omitted. High-cardinality rule counters have a separate RPC.
func (m *ACLService) Metrics(ctx context.Context, tags ...metrics.Label) ([]metrics.Sample, error) {
	collected, err := m.moduleMetricsFlight.Do(ctx, m.collectDataplaneMetrics)
	if err != nil {
		return nil, err
	}

	var grpcMetrics []metrics.Sample
	if m.metrics != nil {
		grpcMetrics = m.metrics.Collect()
	}
	all := slices.Concat(collected, grpcMetrics)
	return metrics.Filter(all, tags), nil
}

// RulePosition identifies a configuration at one place in the pipeline.
type RulePosition struct {
	Config   string
	Device   string
	Pipeline string
	Function string
	Chain    string
}

// Matches compares non-empty selector fields literally.
func (m RulePosition) Matches(selector RulePosition) bool {
	return (selector.Config == "" || selector.Config == m.Config) &&
		(selector.Device == "" || selector.Device == m.Device) &&
		(selector.Pipeline == "" || selector.Pipeline == m.Pipeline) &&
		(selector.Function == "" || selector.Function == m.Function) &&
		(selector.Chain == "" || selector.Chain == m.Chain)
}

// RuleCounter holds the totals across all workers for one active rule.
type RuleCounter struct {
	// All counters from the same group share an immutable position.
	Position *RulePosition
	Name     string
	Packets  uint64
	Bytes    uint64
}

// RuleCounters coalesces the shared-memory read across both rule RPCs.
//
// Each caller filters the snapshot independently and streams the totals
// into its response. Rules with zero packets and zero bytes are omitted.
func (m *ACLService) RuleCounters(ctx context.Context, selector RulePosition) (iter.Seq[RuleCounter], error) {
	groups, err := m.readRuleCounterGroups(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, status.Errorf(
			codes.Internal, "failed to read rule counters: %v", err,
		)
	}

	return func(yield func(RuleCounter) bool) {
		for _, group := range groups {
			position := rulePosition(group.Tags)
			if !position.Matches(selector) {
				continue
			}
			for _, counter := range group.Counters {
				packets, bytes := counterTotals(counter)
				if packets == 0 && bytes == 0 {
					continue
				}
				if !yield(RuleCounter{Position: &position, Name: counter.Name, Packets: packets, Bytes: bytes}) {
					return
				}
			}
		}
	}, nil
}

func rulePosition(tags []zone.CounterTag) RulePosition {
	var position RulePosition
	for _, tag := range tags {
		switch tag.Key {
		case "module_name":
			position.Config = tag.Value
		case "device":
			position.Device = tag.Value
		case "pipeline":
			position.Pipeline = tag.Value
		case "function":
			position.Function = tag.Value
		case "chain":
			position.Chain = tag.Value
		}
	}
	return position
}

func counterTotals(counter zone.Counter) (uint64, uint64) {
	var packets, bytes uint64
	for _, values := range counter.Values {
		if len(values) > 0 {
			packets += values[0]
		}
		if len(values) > 1 {
			bytes += values[1]
		}
	}
	return packets, bytes
}

// DrainMetricsReads blocks until every in-flight metrics collection has
// finished.
//
// A collection outlives the request handlers that joined it, so the
// shared memory it reads may only be released after this returns.
func (m *ACLService) DrainMetricsReads() {
	m.moduleMetricsFlight.Drain()
	m.ruleMetricsFlight.Drain()
}

// readRuleCounterGroups returns the per-rule counter groups both
// rule-counter RPCs work on.
//
// The merged read carries no request selectors: every caller filters
// the shared result on its own, so one shared-memory read of the family
// is in flight at a time and releasing that memory is safe after the
// drain. The read pins the dataplane's current generation and releases
// it when done.
func (m *ACLService) readRuleCounterGroups(ctx context.Context) ([]zone.CounterGroup, error) {
	return m.ruleMetricsFlight.Do(ctx, func() ([]zone.CounterGroup, error) {
		generation, err := m.backend.Pin()
		if err != nil {
			return nil, err
		}
		defer generation.Release()

		if reader, ok := m.backend.(countersByTagsReader); ok {
			return reader.CountersByTags(generation, ruleCounterBaseTags())
		}
		return generation.Counters(ruleCounterBaseTags())
	})
}

// ruleCounterBaseTags returns the fixed tag set every per-rule counter
// read matches on: the module's own counters of the runtime kind.
func ruleCounterBaseTags() []zone.CounterTag {
	return []zone.CounterTag{
		{Key: "module_type", Value: moduleType},
		{Key: "kind", Value: "runtime"},
	}
}

// collectDataplaneMetrics reads the structural counters of every position
// the dataplane's current generation runs an ACL configuration at, all
// from one pin of that generation, and the compile metadata of each
// configuration it runs.
func (m *ACLService) collectDataplaneMetrics() ([]metrics.Sample, error) {
	// Taken before the generation is pinned, so a config deleted while
	// the scrape runs still reports the metadata it was published with.
	infos := m.configInfos()

	generation, err := m.backend.Pin()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to pin the dataplane configuration: %v", err)
	}
	defer generation.Release()

	names := aclStructuralCounters

	result := make([]metrics.Sample, 0)
	gaugesEmitted := make(map[string]struct{})
	for pos := range generation.ModulePositions(moduleType) {
		configName := pos.ModuleName

		baseLabels := []metrics.Label{
			{Name: "config", Value: configName},
			{Name: "device", Value: pos.Device},
			{Name: "pipeline", Value: pos.Pipeline},
			{Name: "function", Value: pos.Function},
			{Name: "chain", Value: pos.Chain},
		}

		var counters []zone.Counter
		if counterReader, ok := m.backend.(moduleCounterReader); ok {
			counters, err = counterReader.ModuleCounters(generation, pos, names)
		} else {
			counters, err = generation.ModuleCounters(pos, names)
		}
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to read module counters: %v", err)
		}

		for _, counter := range counters {
			packets, bytes := counterTotals(counter)
			if packets == 0 && bytes == 0 {
				continue
			}

			switch counter.Name {
			case "acl_no_match":
				result = append(result,
					metrics.NewCounterSample("acl_no_match_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_no_match_bytes", bytes, baseLabels...),
				)
			case "acl_action_allow":
				result = append(result,
					metrics.NewCounterSample("acl_action_allow_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_action_allow_bytes", bytes, baseLabels...),
				)
			case "acl_action_deny":
				result = append(result,
					metrics.NewCounterSample("acl_action_deny_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_action_deny_bytes", bytes, baseLabels...),
				)
			case "acl_action_check_pass":
				result = append(result,
					metrics.NewCounterSample("acl_action_check_pass_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_action_check_pass_bytes", bytes, baseLabels...),
				)
			case "acl_action_check_miss":
				result = append(result,
					metrics.NewCounterSample("acl_action_check_miss_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_action_check_miss_bytes", bytes, baseLabels...),
				)
			case "acl_action_create_state":
				result = append(result,
					metrics.NewCounterSample("acl_action_create_state_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_action_create_state_bytes", bytes, baseLabels...),
				)
			case "acl_action_invalid":
				result = append(result,
					metrics.NewCounterSample("acl_action_invalid_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_action_invalid_bytes", bytes, baseLabels...),
				)
			case "acl_action_non_term":
				result = append(result,
					metrics.NewCounterSample("acl_action_non_term_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_action_non_term_bytes", bytes, baseLabels...),
				)
			case "acl_sync_sent":
				result = append(result,
					metrics.NewCounterSample("acl_sync_sent_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_sync_sent_bytes", bytes, baseLabels...),
				)
			case "acl_sync_overflow":
				// Counts sync records discarded because the worker's
				// stash slot was full; it carries no bytes.
				result = append(result,
					metrics.NewCounterSample("acl_sync_overflow_records", packets, baseLabels...),
				)
			case "rx":
				result = append(result,
					metrics.NewCounterSample("acl_rx_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_rx_bytes", bytes, baseLabels...),
				)
			case "tx":
				result = append(result,
					metrics.NewCounterSample("acl_tx_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_tx_bytes", bytes, baseLabels...),
				)
			case "drop":
				result = append(result,
					metrics.NewCounterSample("acl_drop_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_drop_bytes", bytes, baseLabels...),
				)
			case "reschedule":
				result = append(result,
					metrics.NewCounterSample("acl_reschedule_packets", packets, baseLabels...),
					metrics.NewCounterSample("acl_reschedule_bytes", bytes, baseLabels...),
				)
			}
		}

		if _, ok := gaugesEmitted[configName]; !ok {
			gaugesEmitted[configName] = struct{}{}

			configLabels := []metrics.Label{
				{Name: "config", Value: configName},
			}

			if info, ok := infos[configName]; ok {
				result = append(
					result,
					metrics.NewGaugeSample(
						"acl_compilation_time_ns",
						float64(info.CompilationTimeNs),
						configLabels...),
					metrics.NewGaugeSample(
						"acl_filter_rule_count_l2",
						float64(info.FilterRuleCountL2),
						configLabels...),
					metrics.NewGaugeSample(
						"acl_filter_rule_count_ip4",
						float64(info.FilterRuleCountIp4),
						configLabels...),
					metrics.NewGaugeSample(
						"acl_filter_rule_count_ip4_tcp",
						float64(info.FilterRuleCountIp4Tcp),
						configLabels...),
					metrics.NewGaugeSample(
						"acl_filter_rule_count_ip4_udp",
						float64(info.FilterRuleCountIp4Udp),
						configLabels...),
					metrics.NewGaugeSample(
						"acl_filter_rule_count_ip4_icmp",
						float64(info.FilterRuleCountIp4Icmp),
						configLabels...),
					metrics.NewGaugeSample(
						"acl_filter_rule_count_ip6",
						float64(info.FilterRuleCountIp6),
						configLabels...),
					metrics.NewGaugeSample(
						"acl_filter_rule_count_ip6_tcp",
						float64(info.FilterRuleCountIp6Tcp),
						configLabels...),
					metrics.NewGaugeSample(
						"acl_filter_rule_count_ip6_udp",
						float64(info.FilterRuleCountIp6Udp),
						configLabels...),
					metrics.NewGaugeSample(
						"acl_filter_rule_count_ip6_icmp",
						float64(info.FilterRuleCountIp6Icmp),
						configLabels...),
				)
			}
		}
	}

	return result, nil
}
