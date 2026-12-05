//go:build linux && (amd64 || arm64)

// Package fwstatemaptest writes fwstate maps for tests as the dataplane
// does and reads them as the control plane does: it appends sync records
// to a worker's stash as ACL does and finds states through the map's
// cursor reads, without inserting any.
//
// Only tests import it, and only while the workers are idle.
package fwstatemaptest

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// familyOffset is the place in a sync frame of its address family.
const familyOffset = unsafe.Offsetof(layout.FwStateSyncFrame{}.AddrType)

// ErrRefused marks a batch of records the stash does not take.
var ErrRefused = errors.New("stash batch refused")

// AppendLocalEvents appends the frames as pending records of the worker's
// round, as ACL appends the states it creates; a new round drops the
// records of the earlier one first.
//
// A worker the stash has no slot for, a frame not of a sync frame's size or
// of another family and a batch the slot has no room for are refused, and
// the slot is left as it was. A nat64 map is refused too: it holds
// sessions, not firewall state.
func AppendLocalEvents(fwMap *fwstatemapshm.Map, worker uint16, iteration uint64, frames ...[]byte) error {
	if fwMap.Kind() == fwstatemapshm.KindNAT64 {
		return fwstatemapshm.ErrNoFirewallState
	}
	stash := fwMap.Stash()
	if worker >= stash.WorkerCount {
		return fmt.Errorf("%w: worker %d of %d stash slots", ErrRefused, worker, stash.WorkerCount)
	}
	family := byte(layout.FwStateAddrTypeIp4)
	if fwMap.Kind() == fwstatemapshm.KindV6 {
		family = byte(layout.FwStateAddrTypeIp6)
	}
	for idx, frame := range frames {
		if len(frame) != fwstatemapshm.SyncFrameSize {
			return fmt.Errorf("%w: frame %d of %d bytes", ErrRefused, idx, len(frame))
		}
		if frame[familyOffset] != family {
			return fmt.Errorf("%w: frame %d of family %d", ErrRefused, idx, frame[familyOffset])
		}
	}
	slot := &unsafe.Slice(stash.Slots.Get(), stash.WorkerCount)[worker]
	used := uint64(0)
	if slot.Iteration == iteration {
		used = uint64(slot.Count)
	}
	if uint64(len(frames)) > stash.Size/uint64(fwstatemapshm.StashRecordSize)-used {
		return fmt.Errorf("%w: %d records over %d of the slot's room", ErrRefused, len(frames), used)
	}

	if slot.Iteration != iteration {
		slot.Count = 0
		slot.Iteration = iteration
	}
	for _, frame := range frames {
		record := unsafe.Slice(
			(*byte)(unsafe.Add(unsafe.Pointer(slot.Buffer.Get()), uintptr(slot.Count)*uintptr(fwstatemapshm.StashRecordSize))),
			fwstatemapshm.StashRecordSize,
		)
		copy(record, frame)
		record[layout.FwstateSyncRecordStatusOffset] = fwstatemapshm.StashRecordPending
		slot.Count++
	}
	return nil
}

// StateLookup is a state a lookup found, with its deadline.
type StateLookup struct {
	fwstatemapshm.StateValue
	Deadline uint64
	Found    bool
}

// LookupState looks a state up through the cursor reads of the map's
// layers, newest first, expired states included, so an expired state is
// found until its layer is released.
//
// The deadline is the state's expiry, which the workers keep equal to the
// deadline of its bucket entry. A key of the other family's address size
// is refused, and a nat64 map as well: it holds sessions, not states.
func LookupState(fwMap *fwstatemapshm.Map, key fwstatemapshm.StateKey) (StateLookup, error) {
	if fwMap.Kind() == fwstatemapshm.KindNAT64 {
		return StateLookup{}, fwstatemapshm.ErrNoFirewallState
	}
	size := net.IPv4len
	if fwMap.Kind() == fwstatemapshm.KindV6 {
		size = net.IPv6len
	}
	if len(key.SrcAddr) != size || len(key.DstAddr) != size {
		return StateLookup{}, fmt.Errorf("key addresses of %d and %d bytes in a map of %d", len(key.SrcAddr), len(key.DstAddr), size)
	}
	for layer := range statemap.LayerCount(fwMap.Table().Head.Get()) {
		for index, more := int64(0), true; more; {
			var entries []fwstatemapshm.CursorEntry
			var err error
			entries, index, more, err = fwMap.ReadForward(layer, index, true, 0, fwstatemapshm.MaxCursorBatch)
			if err != nil {
				return StateLookup{}, err
			}
			for _, entry := range entries {
				if sameKey(entry.Key, key) {
					return StateLookup{StateValue: entry.Value, Deadline: entry.Value.ExpiresAt(), Found: true}, nil
				}
			}
		}
	}
	return StateLookup{}, nil
}

// sameKey reports whether two keys name the same state.
func sameKey(left, right fwstatemapshm.StateKey) bool {
	return left.Proto == right.Proto && left.SrcPort == right.SrcPort && left.DstPort == right.DstPort &&
		bytes.Equal(left.SrcAddr, right.SrcAddr) && bytes.Equal(left.DstAddr, right.DstAddr)
}
