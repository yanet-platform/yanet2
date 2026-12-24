//go:build linux && (amd64 || arm64)

package fwstatemapshm

import (
	"encoding/binary"
	"fmt"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
)

const (
	// MaxCursorBatch caps the entries one cursor read returns.
	MaxCursorBatch = 10000

	// SyncFrameSize is the wire size of a sync frame and StashRecordSize
	// the stash bytes a sync record takes.
	SyncFrameSize   = int(layout.FwstateSyncFrameSize)
	StashRecordSize = int(layout.FwstateSyncRecordSize)

	// The decisions a stash record carries: appended, applied to the map
	// and suppressed.
	StashRecordPending    = uint8(layout.FwstateSyncRecordPending)
	StashRecordApplied    = uint8(layout.FwstateSyncRecordApplied)
	StashRecordSuppressed = uint8(layout.FwstateSyncRecordSuppressed)
)

// Stats is what a map reports of its head layer, and how many layers
// await their release.
type Stats struct {
	statemap.Stats
	StaleLayerCount uint32
}

// Stats reports the head layer of the map's first table, zero for a map
// without one, and that table's layers parked awaiting a release.
//
// Of a nat64 map these describe the lan table alone; TablesStats reports
// the wan table's beside them. The workers' counters are read as they
// left them.
func (m *Map) Stats() Stats {
	return m.TablesStats()[0].Stats
}

// TableStats is what one table of a map reports, named by the address
// family its keys are of.
type TableStats struct {
	// Family is "ipv4" or "ipv6": the lan table of a nat64 map is keyed
	// by the original IPv6 flow and its wan table by the translated IPv4
	// one.
	Family string
	Stats
}

// TablesStats reports each table of the map in its order: the one of a
// map of an address family, the lan and the wan one of a nat64 map.
//
// Each entry describes its table's head layer and counts that table's
// layers parked awaiting a release.
func (m *Map) TablesStats() []TableStats {
	tables := m.tables()
	result := make([]TableStats, 0, len(tables))
	for idx, table := range tables {
		var stats Stats
		if head := table.Head.Get(); head != nil {
			stats.Stats = statemap.LayerStats(head)
		}
		stats.StaleLayerCount = statemap.StaleCount(table)
		result = append(result, TableStats{Family: m.tableFamily(idx), Stats: stats})
	}
	return result
}

// tableFamily names the address family of the table at the place.
func (m *Map) tableFamily(idx int) string {
	switch {
	case m.kind == KindNAT64 && idx == 0:
		return "ipv6"
	case m.kind == KindNAT64:
		return "ipv4"
	case m.kind == KindV6:
		return "ipv6"
	default:
		return "ipv4"
	}
}

// StateKey is a state's key with its addresses copied: four bytes each
// for IPv4, sixteen for IPv6.
type StateKey struct {
	Proto   uint32
	SrcPort uint32
	DstPort uint32
	SrcAddr []byte
	DstAddr []byte
}

// StateValue is a state's value as the workers keep it.
type StateValue struct {
	External bool
	// Flags is the raw byte of both directions' TCP flags.
	Flags uint32
	// LastTTL is the TTL, in nanoseconds, of the state's last refresh.
	LastTTL         uint64
	CreatedAt       uint64
	UpdatedAt       uint64
	PacketsBackward uint64
	PacketsForward  uint64
}

// ExpiresAt returns when the state expires, as fwstate_value_expires_at
// does.
func (m StateValue) ExpiresAt() uint64 {
	return m.UpdatedAt + m.LastTTL
}

// CursorEntry is a state a cursor read returns, with its index in the
// layer and whether it expired at the read's time.
type CursorEntry struct {
	Key     StateKey
	Value   StateValue
	Idx     uint32
	Expired bool
}

// ReadForward reads up to count states of a layer, 0 the head, from the
// index up, as fwstate_cursor_read_forward does.
//
// It returns the states, the index to continue from and whether states
// may follow. The read stops at the slots the workers have taken, skips
// slots never written and, unless asked for, expired states; count is
// capped at MaxCursorBatch. A layer the table does not have is an invalid
// map, and a nat64 map is refused: its entries are sessions. The slots are
// read as the workers left them.
func (m *Map) ReadForward(layer uint32, index int64, includeExpired bool, now uint64, count uint32) ([]CursorEntry, int64, bool, error) {
	return m.read(layer, index, includeExpired, now, count, false)
}

// ReadBackward is ReadForward from the index down, as
// fwstate_cursor_read_backward does; an index past the slots taken starts
// from the last of them.
func (m *Map) ReadBackward(layer uint32, index int64, includeExpired bool, now uint64, count uint32) ([]CursorEntry, int64, bool, error) {
	return m.read(layer, index, includeExpired, now, count, true)
}

// read runs a cursor read in either direction.
func (m *Map) read(
	layerIndex uint32,
	position int64,
	includeExpired bool,
	now uint64,
	count uint32,
	backward bool,
) ([]CursorEntry, int64, bool, error) {
	// The cursor reads firewall state. The entries of a nat64 map are
	// sessions, which it does not read.
	if m.kind == KindNAT64 {
		return nil, 0, false, ErrNoFirewallState
	}
	layer := m.Table().Head.Get()
	for idx := uint32(0); layer != nil && idx < layerIndex; idx++ {
		layer = layer.Next.Get()
	}
	if layer == nil {
		return nil, 0, false, fmt.Errorf("%w: map %q has no layer %d", ErrInvalidMap, m.name, layerIndex)
	}
	if count == 0 || position < 0 {
		return nil, position, false, nil
	}
	count = min(count, MaxCursorBatch)

	view, err := m.views.Open(m.instance, layer)
	if err != nil {
		return nil, position, false, err
	}
	var entries []CursorEntry
	// A worker can briefly reserve a slot past the end before rolling back.
	limit := int64(min(atomic.LoadUint32(&layer.KeyCursor), layer.IndexSize))
	switch {
	case limit == 0:
	case backward:
		for position = min(position, limit-1); uint32(len(entries)) < count && position >= 0; position-- {
			entries = m.appendEntry(entries, view, position, includeExpired, now)
		}
	default:
		for ; uint32(len(entries)) < count && position < limit; position++ {
			entries = m.appendEntry(entries, view, position, includeExpired, now)
		}
	}

	if backward {
		return entries, position, position > -1, nil
	}
	return entries, position, position < int64(min(atomic.LoadUint32(&layer.KeyCursor), layer.IndexSize)), nil
}

// appendEntry appends the state at a slot, unless the slot is past the
// layer or was never written or holds a state expired at that time that
// is not asked for, as fwstate_cursor_read_entry does.
func (m *Map) appendEntry(entries []CursorEntry, view *statemap.View, position int64, includeExpired bool, now uint64) []CursorEntry {
	idx := uint32(position)
	slot := view.Value(idx)
	if slot == nil {
		return entries
	}
	value := (*layout.FwStateValue)(slot)
	if value.UpdatedAt == 0 {
		return entries
	}
	decoded := DecodeValue(value)
	expired := decoded.ExpiresAt() <= now
	if expired && !includeExpired {
		return entries
	}
	return append(entries, CursorEntry{Key: m.decodeKey(view.Key(idx)), Value: decoded, Idx: idx, Expired: expired})
}

// decodeKey copies a state's key of the map's family.
func (m *Map) decodeKey(key unsafe.Pointer) StateKey {
	header := (*layout.FwStateKeyHdr)(key)
	decoded := StateKey{Proto: uint32(header.Proto), SrcPort: uint32(header.SrcPort), DstPort: uint32(header.DstPort)}
	if m.kind == KindV6 {
		key6 := (*layout.Fw6StateKey)(key)
		decoded.SrcAddr, decoded.DstAddr = append([]byte(nil), key6.SrcAddr[:]...), append([]byte(nil), key6.DstAddr[:]...)
		return decoded
	}
	key4 := (*layout.Fw4StateKey)(key)
	decoded.SrcAddr = binary.NativeEndian.AppendUint32(nil, key4.SrcAddr)
	decoded.DstAddr = binary.NativeEndian.AppendUint32(nil, key4.DstAddr)
	return decoded
}

// DecodeValue copies a state's value as the workers left it.
func DecodeValue(value *layout.FwStateValue) StateValue {
	return StateValue{
		External:        value.External,
		Flags:           uint32(*(*uint8)(unsafe.Pointer(&value.Flags))),
		LastTTL:         lastTTL(value),
		CreatedAt:       value.CreatedAt,
		UpdatedAt:       value.UpdatedAt,
		PacketsBackward: value.PacketsBackward,
		PacketsForward:  value.PacketsForward,
	}
}

// lastTTL reads a value's 48-bit TTL from its bit-field storage.
//
// On the supported ABIs, little-endian amd64 and arm64, the field takes
// bits 16 to 63 of the value's first word, after the external flag and the
// TCP flags: the six bytes the view keeps as its storage, least
// significant first.
func lastTTL(value *layout.FwStateValue) uint64 {
	var word [8]byte
	copy(word[:], value.Bits2[:])
	return binary.LittleEndian.Uint64(word[:])
}

// StashRecord is a copy of a sync record of a worker's stash: the frame's
// wire bytes and the record's decision.
type StashRecord struct {
	Frame  []byte
	Status uint8
}

// StashRecords copies the records of a worker's stash as the worker last
// left them.
//
// A worker reuses its slot every round, so the copy means something only
// while the worker is idle. A worker the stash has no slot for is an
// invalid map, and a nat64 map holds no firewall state to sync.
func (m *Map) StashRecords(worker uint16) ([]StashRecord, error) {
	if m.kind == KindNAT64 {
		return nil, ErrNoFirewallState
	}
	slot, err := stashSlot(m.stash(), worker)
	if err != nil {
		return nil, err
	}
	records := make([]StashRecord, 0, slot.Count)
	for idx := range slot.Count {
		record := recordAt(slot, idx)
		records = append(records, StashRecord{
			Frame:  append([]byte(nil), record[:SyncFrameSize]...),
			Status: record[layout.FwstateSyncRecordStatusOffset],
		})
	}
	return records, nil
}

// StashLayout is where a worker's stash slot and records lie, and the
// size of its buffer.
type StashLayout struct {
	SlotAddress    uintptr
	RecordsAddress uintptr
	StashSize      uint64
}

// StashLayout reads where a worker's stash slot and buffer lie; a worker
// the stash has no slot for is an invalid map, and a nat64 map holds no
// firewall state to sync.
func (m *Map) StashLayout(worker uint16) (StashLayout, error) {
	if m.kind == KindNAT64 {
		return StashLayout{}, ErrNoFirewallState
	}
	stash := m.stash()
	slot, err := stashSlot(stash, worker)
	if err != nil {
		return StashLayout{}, err
	}
	return StashLayout{
		SlotAddress:    uintptr(unsafe.Pointer(slot)),
		RecordsAddress: uintptr(unsafe.Pointer(slot.Buffer.Get())),
		StashSize:      stash.Size,
	}, nil
}
