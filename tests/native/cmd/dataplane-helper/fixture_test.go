//go:build cgo && linux && (amd64 || arm64)

package main

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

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
		offset := m.Offset(unsafe.Pointer(gen))
		if err := m.Deliver(offset); err != nil {
			t.Errorf("deliver generation %d: %v", gen.Gen, err)
		}
	}
}

// CounterPath identifies a per-module counter inside the dataplane
// configuration tree.
type CounterPath = zone.ModulePosition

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
