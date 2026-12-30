//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// ClockDomain identifies the operator and distributor budget clock.
func ClockDomain() (string, error) {
	return clockDomain("CLOCK_BOOTTIME")
}

// SessionClockDomain identifies the instance's TSC-derived worker time.
func SessionClockDomain(instance *zone.Instance) (string, error) {
	return clockDomain(fmt.Sprintf("YANET_WORKER:%d", instance.Dp.InstanceIdx))
}

func clockDomain(name string) (string, error) {
	namespace, err := os.Readlink("/proc/self/ns/time")
	if err != nil {
		return "", err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	identity := strings.TrimSpace(string(boot))
	if len(identity) != 36 || namespace == "" {
		return "", fmt.Errorf("invalid Linux clock identity")
	}
	return name + ":" + identity + ":" + namespace, nil
}

// WorkerMillis reads the latest published round, including submillisecond time
// that rounds down to zero.
func WorkerMillis(instance *zone.Instance) (uint64, error) {
	nanoseconds, ok := instance.CurrentTime()
	if !ok {
		return 0, errors.New("worker time unavailable")
	}
	return nanoseconds / 1_000_000, nil
}

// MonotonicMillis reads Linux boot time, including time spent suspended.
func MonotonicMillis() (uint64, error) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		return 0, err
	}
	if now.Sec < 0 || uint64(now.Sec) > (math.MaxUint64-999)/1000 {
		return 0, fmt.Errorf("invalid monotonic time")
	}
	return uint64(now.Sec)*1000 + uint64(now.Nsec)/1_000_000, nil
}

var errSlotChanged = errors.New("session slot changed while reading")

// ReadStableSlot gives a concurrent writer a bounded chance to finish.
//
// The caller keeps the layer pinned across yields. A retry never consumes
// another physical position in the page.
func ReadStableSlot(ctx context.Context, layer *layout.Fwmap, slot uint32) (layout.L3sKey, layout.L3sValue, error) {
	const attempts = 8
	for attempt := 1; ; attempt++ {
		key, value, err := ReadSlot(layer, slot)
		if err != errSlotChanged || attempt == attempts {
			return key, value, err
		}
		runtime.Gosched()
		select {
		case <-ctx.Done():
			return layout.L3sKey{}, layout.L3sValue{}, ctx.Err()
		default:
		}
	}
}

// ReadSlot copies a physical record under the sequence published by l3s_commit.
//
// The caller pins the generation. Never pin a writer lock across processes:
// a reader exiting mid-copy must not strand workers.
func ReadSlot(layer *layout.Fwmap, slot uint32) (layout.L3sKey, layout.L3sValue, error) {
	var key layout.L3sKey
	var value layout.L3sValue
	if layer == nil || slot >= layer.IndexSize || uintptr(layer.KeySize) != unsafe.Sizeof(key) || uintptr(layer.ValueSize) != unsafe.Sizeof(value) || layer.KeysInChunk == 0 || layer.ValuesInChunk == 0 {
		return key, value, fmt.Errorf("invalid L3B session geometry")
	}
	k, v := statemap.Key(layer, slot), statemap.Value(layer, slot)
	if k == nil || v == nil || uintptr(k)%8 != 0 || uintptr(v)%8 != 0 {
		return key, value, fmt.Errorf("invalid L3B session storage")
	}
	sequence := &(*layout.L3sValue)(v).Sequence
	before := atomic.LoadUint64(sequence)
	if before == 0 {
		return key, value, nil
	}
	if before&1 == 0 {
		loadWords(unsafe.Pointer(&key), k, unsafe.Sizeof(key))
		loadWords(unsafe.Pointer(&value), v, unsafe.Offsetof(value.Sequence))
		if before == atomic.LoadUint64(sequence) {
			value.Sequence = before
			return key, value, nil
		}
	}
	return layout.L3sKey{}, layout.L3sValue{}, errSlotChanged
}

func loadWords(dst, src unsafe.Pointer, size uintptr) {
	for offset := uintptr(0); offset < size; offset += 8 {
		*(*uint64)(unsafe.Add(dst, offset)) = atomic.LoadUint64((*uint64)(unsafe.Add(src, offset)))
	}
}

// ReadSessions pages over records while the caller holds service and table leases.
func (m *VirtualService) ReadSessions(instance *zone.Instance, cursor uint64, limit uint32) ([]Session, uint64, uint64, error) {
	if limit == 0 {
		limit = 1
	}
	if m.object == nil {
		return nil, 0, 0, fmt.Errorf("virtual service is freed")
	}
	now, err := WorkerMillis(instance)
	if err != nil {
		return nil, 0, 0, err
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
		end := min(layer.IndexSize, atomic.LoadUint32(&layer.KeyCursor))
		for ; slot < end && uint32(len(sessions)) < limit; slot++ {
			firstKey, firstValue, err := ReadSlot(layer, slot)
			if err != nil {
				return nil, 0, 0, err
			}
			if firstValue.ExpiresAt <= now {
				continue
			}
			source, validSource := sessionAddress(firstKey.Family, firstKey.SrcAddr)
			real, validReal := sessionAddress(firstValue.Family, firstValue.Destination)
			if !validSource || !validReal {
				continue
			}
			vip, _ := sessionAddress(firstKey.Family, firstKey.DstAddr)
			sessions = append(sessions, Session{
				SourceAddress: source, SourcePort: firstKey.SrcPort, VIPAddress: vip, VIPPort: firstKey.DstPort,
				Transport: firstKey.Transport, PortsPresent: firstKey.PortsPresent != 0,
				RealAddress: real, RealPort: firstValue.Port, RealPortPresent: firstValue.PortPresent != 0,
				RealIncarnation: firstValue.Incarnation, ExpiresAt: firstValue.ExpiresAt,
			})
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
