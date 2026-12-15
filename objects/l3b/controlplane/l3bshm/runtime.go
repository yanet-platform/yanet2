//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"fmt"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

func (m *VirtualService) validateRing(indexes []uint32) error {
	if m.object == nil {
		return fmt.Errorf("virtual service is freed")
	}
	value := &m.object.VirtualService
	ring := &value.RealRing
	if uint64(len(indexes)) > uint64(ring.Capacity) {
		return fmt.Errorf("ring count exceeds capacity")
	}
	for _, index := range indexes {
		if index >= value.RealServerCount {
			return fmt.Errorf("invalid real server index %d", index)
		}
	}
	return nil
}

// InitRing copies the initial selector before publication makes it visible.
//
// The caller exclusively owns the candidate until initialization completes.
func (m *VirtualService) InitRing(indexes []uint32) error {
	if err := m.validateRing(indexes); err != nil {
		return err
	}
	ring := &m.object.VirtualService.RealRing
	if atomic.LoadUint64(&m.object.CpObject.Entity.ConfigItem.Refcnt) != 0 || ring.Sequence != 0 {
		return fmt.Errorf("ring already published or initialized")
	}
	copy(unsafe.Slice(ring.ServerIndexes.Get(), ring.Capacity), indexes)
	ring.Count = uint32(len(indexes))
	ring.Sequence = 2
	return nil
}

// UpdateRing checks the entire replacement before changing the live ring.
//
// The caller serializes writers. Atomic payload stores pair with the C
// reader's acquire loads; the sequence rejects reads during replacement.
func (m *VirtualService) UpdateRing(indexes []uint32) error {
	if err := m.validateRing(indexes); err != nil {
		return err
	}
	ring := &m.object.VirtualService.RealRing
	sequence := atomic.LoadUint32(&ring.Sequence)
	if sequence&1 != 0 || sequence >= ^uint32(0)-1 {
		return fmt.Errorf("ring sequence exhausted or unstable; replace the virtual service")
	}
	atomic.StoreUint32(&ring.Sequence, sequence+1)
	storage := unsafe.Slice(ring.ServerIndexes.Get(), ring.Capacity)
	for idx, index := range indexes {
		atomic.StoreUint32(&storage[idx], index)
	}
	atomic.StoreUint32(&ring.Count, uint32(len(indexes)))
	atomic.StoreUint32(&ring.Sequence, sequence+2)
	return nil
}

// SetRealServerState changes traffic eligibility independently of ring rebuilds.
func (m *VirtualService) SetRealServerState(index uint32, enabled bool) error {
	if m.object == nil {
		return fmt.Errorf("virtual service is freed")
	}
	value := &m.object.VirtualService
	if index >= value.RealServerCount {
		return fmt.Errorf("real server index %d is out of range", index)
	}
	state := uint32(layout.L3bRealDisabled)
	if enabled {
		state = uint32(layout.L3bRealEnabled)
	}
	atomic.StoreUint32((*uint32)(unsafe.Pointer(&unsafe.Slice(value.RealServers.Get(), value.RealServerCount)[index].State)), state)
	return nil
}
