package acl_test

import (
	"context"
	"iter"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/common/metricsfb/metricstest"
	metricsfb "github.com/yanet-platform/yanet2/common/metricsfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/tests/acltest"
)

// spyMetricsSource records the tags it receives and returns a fixed slice
// of metrics for MetricsService wiring tests.
type spyMetricsSource struct {
	metrics     []metrics.Sample
	ruleMetrics []acl.RuleCounter

	receivedTags []metrics.Label
	receivedRule acl.RulePosition
}

type counterRead struct {
	generation   *zone.Generation
	counterNames []string
}

type counterSpyBackend struct {
	*fakeBackend

	pinned       []*zone.Generation
	counterReads []counterRead
	counters     map[string][]zone.Counter
}

// newCounterSpyBackend returns a backend that records its pins and bounded
// counter reads.
func newCounterSpyBackend(
	instance *zone.Instance,
	counters map[string][]zone.Counter,
) *counterSpyBackend {
	backend := newFakeBackend()
	backend.instance = instance
	return &counterSpyBackend{fakeBackend: backend, counters: counters}
}

// Pin records the generation it pins.
func (m *counterSpyBackend) Pin() (*zone.Generation, error) {
	generation, err := m.fakeBackend.Pin()
	if err != nil {
		return nil, err
	}
	m.pinned = append(m.pinned, generation)
	return generation, nil
}

// ModuleCounters records the requested names before returning fixed values.
func (m *counterSpyBackend) ModuleCounters(
	generation *zone.Generation,
	position zone.ModulePosition,
	counterNames []string,
) ([]zone.Counter, error) {
	m.counterReads = append(m.counterReads, counterRead{
		generation:   generation,
		counterNames: append([]string(nil), counterNames...),
	})
	return append([]zone.Counter(nil), m.counters[position.ModuleName]...), nil
}

// Pinned returns the generations the backend pinned.
func (m *counterSpyBackend) Pinned() []*zone.Generation {
	return append([]*zone.Generation(nil), m.pinned...)
}

// CounterReads returns the counter reads observed by the backend.
func (m *counterSpyBackend) CounterReads() []counterRead {
	return append([]counterRead(nil), m.counterReads...)
}

func (m *spyMetricsSource) Metrics(ctx context.Context, tags ...metrics.Label) ([]metrics.Sample, error) {
	m.receivedTags = tags
	return m.metrics, nil
}

func (m *spyMetricsSource) RuleCounters(ctx context.Context, selector acl.RulePosition) (iter.Seq[acl.RuleCounter], error) {
	m.receivedRule = selector
	return slices.Values(m.ruleMetrics), nil
}

// verifies that an untagged scrape reads only the fixed counter set and
// exports generic worker totals without histogram or rule metrics.
func Test_ACLMetrics_UntaggedScrapeUsesBoundedGenericCounters(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newCounterSpyBackend(instance, map[string][]zone.Counter{
		"acl0": {
			{Name: "rx", Values: [][]uint64{{1, 100}, {2, 200}}},
			{Name: "tx", Values: [][]uint64{{3, 300}, {4, 400}}},
			{Name: "drop", Values: [][]uint64{{5, 500}, {6, 600}}},
			{Name: "reschedule", Values: [][]uint64{{7, 700}, {8, 800}}},
			{Name: "hist_0", Values: [][]uint64{{11, 1100, 11000}}},
			{Name: "rule_counter", Values: [][]uint64{{12, 1200}}},
			{Name: "acl_sync_overflow", Values: [][]uint64{{13}, {14}}},
		},
	})
	service := acl.NewACLService(backend)

	collected, err := service.Metrics(t.Context())
	require.NoError(t, err)

	expectedQuery := []string{
		"rx", "tx", "drop", "reschedule", "acl_no_match",
		"acl_action_allow", "acl_action_deny", "acl_action_check_pass",
		"acl_action_check_miss", "acl_action_create_state", "acl_action_invalid",
		"acl_action_non_term", "acl_sync_sent", "acl_sync_overflow",
	}
	pinned := backend.Pinned()
	require.Len(t, pinned, 1)
	reads := backend.CounterReads()
	require.Len(t, reads, 5)
	for _, read := range reads {
		require.Same(t, pinned[0], read.generation)
		require.Equal(t, expectedQuery, read.counterNames)
	}

	expectedMetrics := map[string]uint64{
		"acl_rx_packets":            3,
		"acl_rx_bytes":              300,
		"acl_tx_packets":            7,
		"acl_tx_bytes":              700,
		"acl_drop_packets":          11,
		"acl_drop_bytes":            1100,
		"acl_reschedule_packets":    15,
		"acl_reschedule_bytes":      1500,
		"acl_sync_overflow_records": 27,
	}
	require.Equal(t, expectedMetrics, counterValues(t, collected))
}

// counterValues returns the values of the counters among the samples by
// name, each sampled once.
func counterValues(t *testing.T, samples []metrics.Sample) map[string]uint64 {
	t.Helper()
	values := map[string]uint64{}
	for _, sample := range samples {
		if sample.Type != metrics.SampleTypeCounter {
			continue
		}
		require.NotContains(t, values, sample.Name)
		values[sample.Name] = sample.Counter
	}
	return values
}

// Test_ACLMetrics_QueriesRegisteredCounters verifies that the structural
// counter read asks for exactly the counters a built configuration's
// counter registry holds, so no registered counter goes unread and no
// name is queried that no configuration registers.
func Test_ACLMetrics_QueriesRegisteredCounters(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newCounterSpyBackend(instance, nil)
	service := acl.NewACLService(backend)

	_, err := service.Metrics(t.Context())
	require.NoError(t, err)

	generation, err := instance.Pin()
	require.NoError(t, err)
	t.Cleanup(generation.Release)
	module := generation.LookupModule("acl", "acl0")
	require.NotNil(t, module)
	registry := &module.CounterRegistry
	var registered []string
	for idx := range registry.Count {
		name := registry.Counter(idx)
		registered = append(registered, shm.String(name.Name[:]))
	}

	reads := backend.CounterReads()
	require.NotEmpty(t, reads)
	for _, read := range reads {
		require.ElementsMatch(t, registered, read.counterNames)
	}
}

// Test_ACLMetrics_ExportsActionCounters verifies that every action and
// state counter an ACL configuration registers reaches the scrape as a
// packets and a bytes metric.
func Test_ACLMetrics_ExportsActionCounters(t *testing.T) {
	names := []string{
		"acl_no_match", "acl_action_allow", "acl_action_deny",
		"acl_action_check_pass", "acl_action_check_miss",
		"acl_action_create_state", "acl_action_invalid", "acl_action_non_term",
		"acl_sync_sent",
	}
	counters := make([]zone.Counter, 0, len(names))
	expected := map[string]uint64{}
	for idx, name := range names {
		packets := uint64(idx + 1)
		counters = append(counters, zone.Counter{Name: name, Values: [][]uint64{{packets, 100 * packets}}})
		expected[name+"_packets"] = packets
		expected[name+"_bytes"] = 100 * packets
	}
	instance := newMetricsSnapshotHarness(t)
	backend := newCounterSpyBackend(instance, map[string][]zone.Counter{"acl0": counters})
	service := acl.NewACLService(backend)

	collected, err := service.Metrics(t.Context())
	require.NoError(t, err)

	require.Equal(t, expected, counterValues(t, collected))
}

// TestMetricsServiceGetMetricsForwardsTags verifies that GetMetrics forwards
// the request's tags into the source unchanged and returns exactly what the
// source produces, since filtering now lives inside Metrics.
func TestMetricsServiceGetMetricsForwardsTags(t *testing.T) {
	samples := []metrics.Sample{metrics.NewCounterSample("acl_action_allow_packets", 42)}

	tests := []struct {
		name string
		tags []metrics.Label
	}{
		{
			name: "no tags",
			tags: nil,
		},
		{
			name: "counter tag",
			tags: []metrics.Label{{Name: "counter", Value: ""}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := &spyMetricsSource{metrics: samples}
			service := acl.NewMetricsService(source)

			response, err := service.GetMetrics(t.Context(), fbtest.Receive(metricsfb.NewRequest(test.tags...)))

			require.NoError(t, err)
			require.Len(t, source.receivedTags, len(test.tags))
			for idx, tag := range test.tags {
				require.Equal(t, metrics.Label{Name: tag.Name, Value: tag.Value}, source.receivedTags[idx])
			}
			got := metricstest.Samples(fbtest.Receive(response))
			require.Len(t, got, 1)
			require.Equal(t, "acl_action_allow_packets", got[0].Name)
			require.Equal(t, uint64(42), got[0].Counter)
		})
	}
}

// TestMetricsServiceGetMetricsRulesUsesRuleSource verifies that
// GetMetricsRules forwards its selectors to the rule source and returns what
// that source produces, keeping the two reads apart.
func TestMetricsServiceGetMetricsRulesUsesRuleSource(t *testing.T) {
	position := acl.RulePosition{Config: "test", Device: "port0", Pipeline: "pipe", Function: "fn", Chain: "chain"}
	source := &spyMetricsSource{ruleMetrics: []acl.RuleCounter{
		{Position: &position, Name: "rule", Packets: 7, Bytes: 128},
	}}
	service := acl.NewMetricsService(source)
	response, err := service.GetMetricsRules(t.Context(), acltest.RuleSelector(position).Request())
	require.NoError(t, err)
	require.Equal(t, position, source.receivedRule)
	require.Nil(t, source.receivedTags)
	got := metricstest.Samples(fbtest.Receive(response))
	require.Len(t, got, 2)
	require.Equal(t, "acl_rule_packets", got[0].Name)
	require.Equal(t, uint64(7), got[0].Counter)
	require.Equal(t, "acl_rule_bytes", got[1].Name)
	require.Equal(t, uint64(128), got[1].Counter)
	for _, metric := range got {
		require.Equal(t, []metrics.Label{
			{Name: "config", Value: "test"}, {Name: "device", Value: "port0"},
			{Name: "pipeline", Value: "pipe"}, {Name: "function", Value: "fn"},
			{Name: "chain", Value: "chain"}, {Name: "counter", Value: "rule"},
		}, metric.Labels)
	}
}
