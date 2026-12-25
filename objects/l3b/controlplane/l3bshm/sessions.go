//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"fmt"
	"net/netip"
	"sync/atomic"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// ReadSessions preserves v1's best-effort physical-slot listing.
//
// The caller holds service and table leases. Comparing two copies can detect
// concurrent changes but does not guarantee a consistent record or snapshot.
// Listing never rotates or frees layers.
func (m *VirtualService) ReadSessions(instance *zone.Instance, cursor uint64, limit uint32) ([]Session, uint64, uint64, error) {
	if m.object == nil {
		return nil, 0, 0, fmt.Errorf("virtual service is freed")
	}
	return m.table.ReadSessions(instance, cursor, limit)
}

// ReadSessions lists slots under the caller's table lease.
func (m *SessionTable) ReadSessions(instance *zone.Instance, cursor uint64, limit uint32) ([]Session, uint64, uint64, error) {
	if limit == 0 {
		limit = 1
	}
	now, ok := instance.CurrentTime()
	if !ok {
		return nil, 0, 0, fmt.Errorf("dataplane current time is unavailable")
	}
	if cursor == ^uint64(0) {
		return nil, 0, now, nil
	}
	sessions := make([]Session, 0, limit)
	layerIndex, slot := uint32(cursor>>32), uint32(cursor)
	layer := m.object.Table.Head.Load()
	for index := uint32(0); layer != nil; index, layer = index+1, layer.Next.Load() {
		if index < layerIndex {
			continue
		}
		view, err := m.views.Open(instance, layer)
		if err != nil {
			return nil, 0, now, err
		}
		end := min(atomic.LoadUint32(&layer.KeyCursor), layer.IndexSize)
		for ; slot < end && uint32(len(sessions)) < limit; slot++ {
			value := (*layout.L3sValue)(view.Value(slot))
			key := (*layout.L3sKey)(view.Key(slot))
			if key == nil || value == nil {
				continue
			}
			firstKey, firstValue := *key, *value
			if firstKey != *key || firstValue != *value || firstValue.ExpiresAt <= now {
				continue
			}
			source, validSource := sessionAddress(firstKey.Family, firstKey.SrcAddr)
			real, validReal := sessionAddress(firstValue.Family, firstValue.Destination)
			if !validSource || !validReal {
				continue
			}
			sessions = append(sessions, Session{SourceAddress: source, SourcePort: firstKey.SrcPort, RealAddress: real, ExpiresAt: firstValue.ExpiresAt})
		}
		if uint32(len(sessions)) == limit {
			return sessions, uint64(index)<<32 | uint64(slot), now, nil
		}
		layerIndex, slot = index+1, 0
	}
	return sessions, 0, now, nil
}

func sessionAddress(family byte, address [16]byte) (netip.Addr, bool) {
	switch family {
	case 4:
		return netip.AddrFrom4([4]byte(address[:4])), true
	case 6:
		return netip.AddrFrom16(address), true
	default:
		return netip.Addr{}, false
	}
}
