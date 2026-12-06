package dataplaneut

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// NativeAgent returns the native view of an agent the cgo control plane
// attached to the harness, for the native control plane to build and
// publish through.
func (m *Harness) NativeAgent(t testing.TB, attached *ffi.Agent) *agent.Agent {
	t.Helper()
	storage, err := zone.FromMemory(m.storage())
	require.NoError(t, err)
	view := (*layout.Agent)(attached.AsRawPtr())
	for _, instance := range storage.Instances {
		if instance.Dp == view.DpConfig.Get() {
			return &agent.Agent{Instance: instance, Agent: view}
		}
	}
	t.Fatalf("agent %q serves no instance of the harness", shm.String(view.Name[:]))
	return nil
}

// NativeInstance returns the native view of the harness's instance, for
// the native control plane to attach agents to and publish through.
func (m *Harness) NativeInstance(t testing.TB) *zone.Instance {
	t.Helper()
	storage, err := zone.FromMemory(m.storage())
	require.NoError(t, err)
	require.NotEmpty(t, storage.Instances)
	return storage.Instances[0]
}

// NativeDelivery returns the delivery that hands the harness's workers a
// generation the native control plane published, for its update option;
// a failed delivery fails the test.
func (m *Harness) NativeDelivery(t testing.TB) func(*layout.DpConfig, *layout.CpConfigGen) {
	return func(_ *layout.DpConfig, gen *layout.CpConfigGen) {
		offset := uintptr(unsafe.Pointer(gen)) - uintptr(unsafe.Pointer(unsafe.SliceData(m.storage())))
		if err := m.Deliver(uint64(offset)); err != nil {
			t.Errorf("deliver generation %d: %v", gen.Gen, err)
		}
	}
}

// UpdatePlainDevices builds plain devices in the native view of an agent
// the cgo control plane attached and publishes them to the harness's
// workers, returning them in order.
//
// A failed build or publish frees what was built and fails the test.
func (m *Harness) UpdatePlainDevices(t testing.TB, attached *ffi.Agent, devices ...cpconfig.DeviceConfig) []*layout.CpDevice {
	t.Helper()
	return nativetest.UpdatePlainDevices(t, m.NativeAgent(t, attached), m.NativeDelivery(t), devices...)
}

// CounterPath identifies a per-module counter inside the dataplane
// configuration tree.
type CounterPath = zone.ModulePosition

// Counters reads a native counter snapshot and releases its generation before returning.
func (m *Harness) Counters(tb testing.TB, tags []zone.CounterTag, query []string) []zone.Counter {
	tb.Helper()
	return nativetest.NewCounterReader(m.NativeInstance(tb)).Counters(tb, tags, query)
}

// ModuleCounters reads a module position's native counters, selecting names exactly.
func (m *Harness) ModuleCounters(tb testing.TB, path CounterPath, names []string) []zone.Counter {
	tb.Helper()
	return nativetest.NewCounterReader(m.NativeInstance(tb)).ModuleCounters(tb, path, names)
}

// RequireModuleCounter asserts that the named per-module counter at the
// given path holds wantPackets and wantBytes.
//
// The counter is expected to be size 2: [packets, bytes]. Reads worker 0.
func RequireModuleCounter(
	t *testing.T,
	h *Harness,
	path CounterPath,
	counterName string,
	wantPackets, wantBytes uint64,
) {
	t.Helper()
	nativetest.NewCounterReader(h.NativeInstance(t)).RequireModuleCounter(t, path, counterName, wantPackets, wantBytes)
}

// RuleCounters returns the per-rule counters at the given module position,
// optionally filtered by name, read from the module's runtime-kind counter
// storages through the tag query.
func RuleCounters(
	tb testing.TB,
	h *Harness,
	path CounterPath,
	names []string,
) []zone.Counter {
	tb.Helper()
	return nativetest.NewCounterReader(h.NativeInstance(tb)).RuleCounters(tb, path, names)
}

// RequireRuleCounter asserts that the named per-rule counter at the given
// path holds wantPackets and wantBytes.
//
// The counter is expected to be size 2: [packets, bytes]. Reads worker 0.
func RequireRuleCounter(
	t *testing.T,
	h *Harness,
	path CounterPath,
	counterName string,
	wantPackets, wantBytes uint64,
) {
	t.Helper()
	nativetest.NewCounterReader(h.NativeInstance(t)).RequireRuleCounter(t, path, counterName, wantPackets, wantBytes)
}

// SingleValueCounters flattens a native counter slice into a map of
// counter name -> first worker's first value.
//
// Suitable for size-1 counters (pipeline, function, chain, device counters).
// For multi-value counters (e.g. module counters with [packets, bytes]),
// use RequireModuleCounter or read counters[idx].Values directly.
func SingleValueCounters(counters []zone.Counter) map[string]uint64 {
	return nativetest.SingleValueCounters(counters)
}

// ValueCounters flattens a native counter slice into a map of
// counter name -> first worker's values.
func ValueCounters(counters []zone.Counter) map[string][]uint64 {
	return nativetest.ValueCounters(counters)
}
