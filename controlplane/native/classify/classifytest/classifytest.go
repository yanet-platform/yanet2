//go:build linux && (amd64 || arm64)

// Package classifytest supports tests of compiled classifiers: it reads
// committed classifier artefacts as the dataplane reads them and holds
// the naive per-attribute matches a first-match reference is built from.
//
// A test composes the readers in the order its consumer's dataplane
// looks the artefacts up and compares the rule a key resolves to with
// the first rule whose attributes all match the key. The keys worth
// checking are both ends of every elementary interval the rules cut a
// domain into. The package is test support, not a dataplane.
package classifytest

import (
	"encoding/binary"
	"net/netip"
	"slices"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
)

// LineMatches reports whether a rule matches a point of a line domain.
func LineMatches(rule classify.LineRule, point uint32) bool {
	if rule.Absent {
		return false
	}
	return len(rule.Ranges) == 0 || slices.ContainsFunc(rule.Ranges, func(span classify.LineRange) bool {
		return span.From <= point && point <= span.To
	})
}

// Net4Matches reports whether a rule matches an IPv4 address.
func Net4Matches(rule classify.Net4Rule, addr uint32) bool {
	if rule.Absent {
		return false
	}
	var key [4]byte
	binary.BigEndian.PutUint32(key[:], addr)
	return len(rule.Prefixes) == 0 || slices.ContainsFunc(rule.Prefixes, func(prefix netip.Prefix) bool {
		return prefix.Contains(netip.AddrFrom4(key))
	})
}

// DeviceMatches reports whether a rule matches a device.
func DeviceMatches(rule classify.DeviceRule, id uint32) bool {
	if rule.Absent {
		return false
	}
	return len(rule.IDs) == 0 || slices.Contains(rule.IDs, id)
}

// PortMatches reports whether a rule matches a port.
func PortMatches(rule classify.PortRule, port uint16) bool {
	if rule.Absent {
		return false
	}
	return len(rule.Ranges) == 0 || slices.ContainsFunc(rule.Ranges, func(span classify.PortRange) bool {
		return span.From <= port && port <= span.To
	})
}

// FragmentMatches reports whether a rule matches a packet, a fragment or
// a whole one.
func FragmentMatches(rule classify.FragmentRule, fragment bool) bool {
	if rule.Absent {
		return false
	}
	switch rule.Fragment {
	case classify.FragmentNone:
		return !fragment
	case classify.FragmentFrag:
		return fragment
	default:
		return true
	}
}

// Net4Keys returns both ends of every elementary interval the prefixes of
// the rules cut the IPv4 address space into, ascending.
func Net4Keys(rules []classify.Net4Rule) []uint32 {
	keys := []uint32{0, ^uint32(0)}
	for _, rule := range rules {
		for _, prefix := range rule.Prefixes {
			bytes := prefix.Masked().Addr().As4()
			from := binary.BigEndian.Uint32(bytes[:])
			to := from | uint32(uint64(1)<<(32-prefix.Bits())-1)
			keys = append(keys, from, from-1, to, to+1)
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// PortKeys returns both ends of every elementary interval the ranges of
// the rules cut the port domain into, ascending.
func PortKeys(rules []classify.PortRule) []uint16 {
	keys := []uint16{0, classify.PortDomain - 1}
	for _, rule := range rules {
		for _, span := range rule.Ranges {
			keys = append(keys, span.From, span.From-1, span.To, span.To+1)
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// Values returns the values of a committed value line, as the dataplane
// reads them.
func Values(line *layout.Vline) []uint32 {
	return unsafe.Slice(line.Values.Get(), line.Size)
}

// Table returns the rows of a committed value table, as the dataplane
// reads them.
func Table(table *layout.ValueTable) [][]uint32 {
	return sliceRows(&table.Values, table.VDim, table.HDim)
}

// sliceRows returns the vDim rows of hDim cells a slice holds, as the
// dataplane reads them: its cells row after row across its extents.
func sliceRows(slice *layout.ShmVmapDesc, vDim, hDim uint32) [][]uint32 {
	cells := make([]uint32, 0, uint64(vDim)*uint64(hDim))
	if count := slice.ExtentCount; count != 0 {
		extents := unsafe.Slice(slice.Extents.Get(), count)
		for idx := range extents {
			extent := &extents[idx]
			block := unsafe.Slice((*uint32)(unsafe.Pointer(extent.Block.Get())), extent.Bytes/4)
			cells = append(cells, block[:min(len(block), cap(cells)-len(cells))]...)
		}
	}
	rows := make([][]uint32, vDim)
	for row := range rows {
		at := row * int(hDim)
		rows[row] = cells[at : at+int(hDim)]
	}
	return rows
}

// Stretches is the class of every stretch of keys a committed prefix
// tree maps to one class, read through a walk of the tree.
type Stretches[K uint32 | uint64] struct {
	starts  []K
	classes []uint32
}

// readTree walks a prefix tree whose keys are the big-endian bytes of a
// K.
func readTree[K uint32 | uint64](tree *layout.Lpm) Stretches[K] {
	var starts []K
	var classes []uint32
	lpm.Walk(tree, int(unsafe.Sizeof(K(0))), func(from, _ []byte, class uint32) {
		start := K(0)
		for _, octet := range from {
			start = start<<8 | K(octet)
		}
		starts = append(starts, start)
		classes = append(classes, class)
	})
	return Stretches[K]{starts: starts, classes: classes}
}

// ReadNet4 walks the prefix tree of a committed IPv4 network attribute.
func ReadNet4(attr *layout.ClassifyAttrNet4) Stretches[uint32] {
	return readTree[uint32](&attr.Lpm)
}

// Class returns the class of a key.
func (m Stretches[K]) Class(key K) uint32 {
	stretch, found := slices.BinarySearch(m.starts, key)
	if !found {
		stretch--
	}
	return m.classes[stretch]
}
