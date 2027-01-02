//go:build linux && (amd64 || arm64)

package nativetest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// CounterReader reads snapshots from one native instance.
type CounterReader struct {
	instance *zone.Instance
}

// The private field promotes the reader's methods without letting a caller
// redirect a dataplane's counter queries to a different instance.
type counterReader = CounterReader

// NewCounterReader binds counter queries to the supplied instance.
func NewCounterReader(instance *zone.Instance) CounterReader {
	return CounterReader{instance: instance}
}

// Counters reads a native counter snapshot and releases its generation before returning.
func (m CounterReader) Counters(tb testing.TB, tags []zone.CounterTag, query []string) []zone.Counter {
	tb.Helper()
	groups, err := zone.ReadCurrent(m.instance.Pin, func(generation *zone.Generation) ([]zone.CounterGroup, error) {
		return generation.CountersByTags(tags, query)
	})
	require.NoError(tb, err)
	counters := make([]zone.Counter, 0)
	for _, group := range groups {
		counters = append(counters, group.Counters...)
	}
	return counters
}

// ModuleCounters reads a module position's native counters, selecting names exactly.
func (m CounterReader) ModuleCounters(tb testing.TB, path zone.ModulePosition, names []string) []zone.Counter {
	tb.Helper()
	counters, err := zone.ReadCurrent(m.instance.Pin, func(generation *zone.Generation) ([]zone.Counter, error) {
		return generation.ModuleCounters(path, names)
	})
	require.NoError(tb, err)
	return counters
}

// RequireModuleCounter asserts that the named per-module counter at the
// given path holds wantPackets and wantBytes.
//
// The counter is expected to be size 2: [packets, bytes]. Reads worker 0.
func (m CounterReader) RequireModuleCounter(
	t testing.TB,
	path zone.ModulePosition,
	counterName string,
	wantPackets, wantBytes uint64,
) {
	t.Helper()

	counters := m.ModuleCounters(
		t,
		path,
		[]string{counterName},
	)

	requirePacketCounter(t, counters, counterName, wantPackets, wantBytes)
}

// RuleCounters returns the per-rule counters at the given module position,
// optionally filtered by name, read from the module's runtime-kind counter
// storages through the tag query.
func (m CounterReader) RuleCounters(
	tb testing.TB,
	path zone.ModulePosition,
	names []string,
) []zone.Counter {
	tb.Helper()

	return m.Counters(
		tb,
		[]zone.CounterTag{
			{Key: "device", Value: path.Device},
			{Key: "pipeline", Value: path.Pipeline},
			{Key: "function", Value: path.Function},
			{Key: "chain", Value: path.Chain},
			{Key: "module_type", Value: path.ModuleType},
			{Key: "module_name", Value: path.ModuleName},
			{Key: "kind", Value: "runtime"},
		},
		names,
	)
}

// RequireRuleCounter asserts that the named per-rule counter at the given
// path holds wantPackets and wantBytes.
//
// The counter is expected to be size 2: [packets, bytes]. Reads worker 0.
func (m CounterReader) RequireRuleCounter(
	t testing.TB,
	path zone.ModulePosition,
	counterName string,
	wantPackets, wantBytes uint64,
) {
	t.Helper()

	counters := m.RuleCounters(t, path, []string{counterName})

	requirePacketCounter(t, counters, counterName, wantPackets, wantBytes)
}

func requirePacketCounter(t testing.TB, counters []zone.Counter, name string, packets, bytes uint64) {
	t.Helper()
	values, ok := ValueCounters(counters)[name]
	require.True(t, ok, "counter %q not found", name)
	require.GreaterOrEqual(t, len(values), 2, "counter %q needs packet and byte totals", name)
	require.Equal(t, packets, values[0], "counter %q packets", name)
	require.Equal(t, bytes, values[1], "counter %q bytes", name)
}

// SingleValueCounters flattens a native counter slice into a map of
// counter name -> first worker's first value.
//
// Suitable for size-1 counters (pipeline, function, chain, device counters).
// For multi-value counters (e.g. module counters with [packets, bytes]),
// use RequireModuleCounter or read counters[idx].Values directly.
func SingleValueCounters(counters []zone.Counter) map[string]uint64 {
	byName := map[string]uint64{}
	for _, counter := range counters {
		if len(counter.Values) > 0 && len(counter.Values[0]) > 0 {
			byName[counter.Name] = counter.Values[0][0]
		}
	}
	return byName
}

// ValueCounters flattens a native counter slice into a map of
// counter name -> first worker's values.
func ValueCounters(counters []zone.Counter) map[string][]uint64 {
	byName := map[string][]uint64{}
	for _, counter := range counters {
		if len(counter.Values) > 0 && len(counter.Values[0]) > 0 {
			byName[counter.Name] = counter.Values[0]
		}
	}
	return byName
}
