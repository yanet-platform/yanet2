//go:build linux && (amd64 || arm64)

package zone_test

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_Instance_PortCountersIndependentSchemas verifies that distinct ports
// retain schema order and return fresh, owned copies of first counter values.
func Test_Instance_PortCountersIndependentSchemas(t *testing.T) {
	memory := &arena{memory: make([]uint64, 1<<16)}
	dataplane := &alloc[layout.DpConfig](memory, 1)[0]
	ports := alloc[layout.DpPortCounters](memory, 3)
	dataplane.PortCount = 3
	dataplane.PortCounters.Set(&ports[0])
	for idx, counters := range [][]zone.Counter{
		{{Name: "rx.bytes", Values: [][]uint64{{11, 99}}}, {Name: "rx_packets", Values: [][]uint64{{12}}}},
		{{Name: "tx", Values: [][]uint64{{21}}}},
		nil,
	} {
		ports[idx].PortId = uint16(9 - idx)
		copy(ports[idx].PortName[:], []string{"port-nine", "port-eight", "port-seven"}[idx])
		storage := &alloc[layout.CounterStorage](memory, 1)[0]
		craftedCounterValues(memory, &ports[idx].Registry, storage, counters)
		ports[idx].Storage.Set(storage)
	}
	instance := zone.Instance{Dp: dataplane}
	groups, err := instance.PortCounters()
	require.NoError(t, err)
	require.Equal(t, []zone.PortGroup{
		{PortID: 9, PortName: "port-nine", Counters: []zone.PortCounter{{Name: "rx.bytes", Value: 11}, {Name: "rx_packets", Value: 12}}},
		{PortID: 8, PortName: "port-eight", Counters: []zone.PortCounter{{Name: "tx", Value: 21}}},
		{PortID: 7, PortName: "port-seven", Counters: []zone.PortCounter{}},
	}, groups)
	*(*uint64)(unsafe.Pointer(ports[0].Storage.Get().CounterValueHandles.Get().Get())) = 100
	fresh, err := instance.PortCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(100), fresh[0].Counters[0].Value)
	clear(memory.memory)
	require.Equal(t, "port-nine", groups[0].PortName)
	require.Equal(t, zone.PortCounter{Name: "rx.bytes", Value: 11}, groups[0].Counters[0])
	runtime.KeepAlive(memory)
}

// Test_Instance_PortCountersPublication verifies that no ports succeeds but a
// positive count without a published array reports a read failure.
func Test_Instance_PortCountersPublication(t *testing.T) {
	for _, count := range []uint64{0, 1} {
		instance := zone.Instance{Dp: &layout.DpConfig{PortCount: count}}
		groups, err := instance.PortCounters()
		if count == 0 {
			require.NoError(t, err)
			require.Empty(t, groups)
		} else {
			require.Error(t, err)
			require.Nil(t, groups)
		}
	}
}

// Test_Instance_PortCountersRejectInvalidSecondPort verifies that any unreadable
// port discards the entire snapshot, including already copied earlier ports.
func Test_Instance_PortCountersRejectInvalidSecondPort(t *testing.T) {
	cases := []struct {
		name       string
		invalidate func(*layout.DpPortCounters)
	}{
		{"invalid count with missing names", func(port *layout.DpPortCounters) {
			port.Registry.Count = ^uint64(0)
			port.Registry.NameChunks.Set(nil)
		}},
		{"missing registry names", func(port *layout.DpPortCounters) { port.Registry.NameChunks.Set(nil) }},
		{"missing storage", func(port *layout.DpPortCounters) { port.Storage.Set(nil) }},
		{"missing handle array", func(port *layout.DpPortCounters) { port.Storage.Get().CounterValueHandles.Set(nil) }},
		{"zero-sized counter", func(port *layout.DpPortCounters) { port.Registry.Counter(0).Size = 0 }},
		{"missing value", func(port *layout.DpPortCounters) { port.Storage.Get().CounterValueHandles.Get().Set(nil) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := &arena{memory: make([]uint64, 1<<16)}
			dataplane := &alloc[layout.DpConfig](memory, 1)[0]
			ports := alloc[layout.DpPortCounters](memory, 2)
			dataplane.PortCount = 2
			dataplane.PortCounters.Set(&ports[0])
			for idx := range ports {
				ports[idx].PortId = uint16(idx)
				storage := &alloc[layout.CounterStorage](memory, 1)[0]
				craftedCounterValues(memory, &ports[idx].Registry, storage, []zone.Counter{
					{Name: "rx", Values: [][]uint64{{17}}},
				})
				ports[idx].Storage.Set(storage)
			}
			tc.invalidate(&ports[1])
			instance := zone.Instance{Dp: dataplane}
			groups, err := instance.PortCounters()
			require.ErrorContains(t, err, "port 1")
			require.Nil(t, groups)
			runtime.KeepAlive(memory)
		})
	}
}
