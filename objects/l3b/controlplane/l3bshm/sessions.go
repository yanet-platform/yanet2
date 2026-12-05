//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"fmt"
	"net/netip"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// ReadSessions preserves v1's best-effort physical-slot listing.
//
// The caller holds service and table leases. Each record is copied twice and
// kept only when both copies agree: a record a writer changes in between
// yields the old or the new one, never a torn mix, and is skipped this pass.
// The listing is not a snapshot across records, and this operation never
// rotates or frees layers.
func (m *VirtualService) ReadSessions(instance *zone.Instance, cursor uint64, limit uint32) ([]Session, uint64, uint64, error) {
	if limit == 0 {
		limit = 1
	}
	if m.object == nil {
		return nil, 0, 0, fmt.Errorf("virtual service is freed")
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
	table := (*layout.L3bSessionTableObject)(unsafe.Pointer(m.table.Object()))
	layer := table.Table.Head.Load()
	for index := uint32(0); layer != nil; index, layer = index+1, layer.Next.Load() {
		if index < layerIndex {
			continue
		}
		end := atomic.LoadUint32(&layer.KeyCursor)
		for ; slot < end && uint32(len(sessions)) < limit; slot++ {
			value := (*layout.L3sValue)(statemap.Value(layer, slot))
			key := (*layout.L3sKey)(statemap.Key(layer, slot))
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
