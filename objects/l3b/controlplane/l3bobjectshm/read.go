//go:build linux && (amd64 || arm64)

package l3bobjectshm

import (
	"net/netip"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
)

// ReadSessions reads a page of live pins, returning zero when the scan ends.
//
// Workers may update records concurrently. Matching valid copies reject
// observed changes, but do not synchronize with worker writes.
func ReadSessions(table *layout.L3bSessionTableObject, now, cursor uint64, limit uint32) ([]Session, uint64) {
	sessions := []Session{}
	if cursor == ^uint64(0) {
		return sessions, 0
	}
	if limit == 0 {
		limit = 1
	}
	layerIndex, slot := uint32(cursor>>32), uint32(cursor)
	idx := uint32(0)
	for layer := table.Table.Head.Load(); layer != nil; layer = layer.Next.Load() {
		if idx < layerIndex {
			idx++
			continue
		}
		keyLimit := atomic.LoadUint32(&layer.KeyCursor)
		for ; slot < keyLimit && uint32(len(sessions)) < limit; slot++ {
			value := (*layout.L3sValue)(statemap.Value(layer, slot))
			if value == nil {
				continue
			}
			key := (*layout.L3sKey)(statemap.Key(layer, slot))
			if key == nil {
				continue
			}
			firstKey, firstValue := loadKey(key), loadValue(value)
			secondKey := loadKey(key)
			secondValue := loadValue(value)
			if firstKey.Family != secondKey.Family ||
				firstValue.Family != secondValue.Family ||
				firstValue.ExpiresAt != secondValue.ExpiresAt ||
				firstKey.SrcPort != secondKey.SrcPort ||
				firstKey.SrcAddr != secondKey.SrcAddr ||
				firstValue.Destination != secondValue.Destination {
				continue
			}
			if (firstKey.Family != 4 && firstKey.Family != 6) ||
				(firstValue.Family != 4 && firstValue.Family != 6) ||
				firstValue.ExpiresAt <= now {
				continue
			}
			sessions = append(sessions, Session{
				SourceAddress: address(firstKey.Family, firstKey.SrcAddr),
				SourcePort:    firstKey.SrcPort,
				RealAddress:   address(firstValue.Family, firstValue.Destination),
				ExpiresAt:     firstValue.ExpiresAt,
			})
		}
		if uint32(len(sessions)) == limit {
			return sessions, uint64(idx)<<32 | uint64(slot)
		}
		slot = 0
		idx++
	}
	return sessions, 0
}

func loadKey(key *layout.L3sKey) layout.L3sKey {
	var copy layout.L3sKey
	for idx := range unsafe.Sizeof(copy) / 4 {
		*(*uint32)(unsafe.Add(unsafe.Pointer(&copy), idx*4)) = atomic.LoadUint32((*uint32)(unsafe.Add(unsafe.Pointer(key), idx*4)))
	}
	return copy
}
func loadValue(value *layout.L3sValue) layout.L3sValue {
	var copy layout.L3sValue
	for idx := range unsafe.Sizeof(copy) / 8 {
		*(*uint64)(unsafe.Add(unsafe.Pointer(&copy), idx*8)) = atomic.LoadUint64((*uint64)(unsafe.Add(unsafe.Pointer(value), idx*8)))
	}
	return copy
}
func address(family uint8, bytes [16]byte) netip.Addr {
	if family == 4 {
		return netip.AddrFrom4([4]byte(bytes[:4]))
	}
	return netip.AddrFrom16(bytes)
}
