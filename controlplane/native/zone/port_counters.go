//go:build linux && (amd64 || arm64)

package zone

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// PortCounter is the first value of a physical port's named counter.
type PortCounter struct {
	Name  string
	Value uint64
}

// PortGroup owns a physical port's identity and counter values.
type PortGroup struct {
	PortID   uint16
	PortName string
	Counters []PortCounter
}

// PortCounters reads each physical port's independent registry in order.
//
// Ports are dataplane-owned and need no generation pin. A nonzero port
// count whose array has not been published yet fails the snapshot.
func (m *Instance) PortCounters() ([]PortGroup, error) {
	count := m.Dp.PortCount
	first := m.Dp.PortCounters.Get()
	if count != 0 && first == nil {
		return nil, fmt.Errorf("failed to get port counters: array not published")
	}
	ports := unsafe.Slice(first, count)
	result := make([]PortGroup, len(ports))
	for idx := range ports {
		port := &ports[idx]
		registry := &port.Registry
		group := PortGroup{
			PortID:   port.PortId,
			PortName: shm.String(port.PortName[:]),
			Counters: []PortCounter{},
		}
		if registry.Count != 0 {
			storage := port.Storage.Get()
			if registry.Names.Get() == nil || storage == nil || storage.CounterValueHandles.Get() == nil {
				return nil, fmt.Errorf("port %d: missing counter storage", port.PortId)
			}
			group.Counters = make([]PortCounter, registry.Count)
			names := unsafe.Slice(registry.Names.Get(), registry.Count)
			handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
			for counterIdx := range names {
				if names[counterIdx].Size == 0 || handles[counterIdx].Get() == nil {
					return nil, fmt.Errorf("port %d: missing counter value", port.PortId)
				}
				group.Counters[counterIdx] = PortCounter{
					Name:  shm.String(names[counterIdx].Name[:]),
					Value: *(*uint64)(unsafe.Pointer(handles[counterIdx].Get())),
				}
			}
		}
		result[idx] = group
	}
	return result, nil
}
