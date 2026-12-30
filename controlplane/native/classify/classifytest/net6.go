//go:build linux && (amd64 || arm64)

package classifytest

import (
	"encoding/binary"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// Net6Key is an IPv6 address by its halves.
type Net6Key struct {
	Hi uint64
	Lo uint64
}

// Net6Matches reports whether a rule matches an IPv6 address.
func Net6Matches(rule classify.Net6Rule, key Net6Key) bool {
	if rule.Absent {
		return false
	}
	return slices.ContainsFunc(rule.Networks, func(network classify.Net6Network) bool {
		hi, hiMask := halves(network, 0)
		lo, loMask := halves(network, 8)
		return key.Hi&hiMask == hi&hiMask && key.Lo&loMask == lo&loMask
	})
}

// halves returns the half of a network's address and of its mask at an
// offset.
func halves(network classify.Net6Network, offset int) (uint64, uint64) {
	return binary.BigEndian.Uint64(network.Addr[offset:]), binary.BigEndian.Uint64(network.Mask[offset:])
}

// Net6Keys returns every cross of a high and a low half key, the keys of
// each half being both ends of every elementary interval the networks of
// the rules cut it into.
func Net6Keys(rules []classify.Net6Rule) []Net6Key {
	hiKeys, loKeys := Net6HalfKeys(rules)
	keys := make([]Net6Key, 0, len(hiKeys)*len(loKeys))
	for _, hi := range hiKeys {
		for _, lo := range loKeys {
			keys = append(keys, Net6Key{Hi: hi, Lo: lo})
		}
	}
	return keys
}

// Net6HalfKeys returns the keys of each half, ascending: both ends of
// every elementary interval the networks of the rules cut it into.
func Net6HalfKeys(rules []classify.Net6Rule) ([]uint64, []uint64) {
	hiKeys := []uint64{0, ^uint64(0)}
	loKeys := []uint64{0, ^uint64(0)}
	for _, rule := range rules {
		for _, network := range rule.Networks {
			hiKeys = appendEnds(hiKeys, network, 0)
			loKeys = appendEnds(loKeys, network, 8)
		}
	}
	slices.Sort(hiKeys)
	slices.Sort(loKeys)
	return slices.Compact(hiKeys), slices.Compact(loKeys)
}

// appendEnds appends the first and last value of a network's half at an
// offset and the values on both sides of them.
func appendEnds(keys []uint64, network classify.Net6Network, offset int) []uint64 {
	addr, mask := halves(network, offset)
	from := addr & mask
	to := from | ^mask
	return append(keys, from, from-1, to, to+1)
}

const net6PageSize = int(layout.Net6PageSize)

// Net6Classes is a snapshot of the two interval indexes and join table
// of a committed IPv6 network attribute.
type Net6Classes struct {
	hi, lo                 []uint32
	hiShift, loShift       byte
	stride                 int
	directory, pool        []uint32
	widePages, wideClasses bool
}

// ReadNet6 reads a committed IPv6 network attribute.
func ReadNet6(attr *layout.ClassifyAttrNet6) Net6Classes {
	cells := sliceCells(&attr.Comb.Words)
	size := int(attr.PageCount) * net6PageSize
	if attr.WideClasses == 0 {
		size /= 2
	}
	return Net6Classes{
		hi:          sliceCells(&attr.Hi.Words),
		lo:          sliceCells(&attr.Lo.Words),
		hiShift:     attr.HiShift,
		loShift:     attr.LoShift,
		stride:      (int(attr.Columns) + net6PageSize - 1) / net6PageSize,
		directory:   cells[size:],
		pool:        cells[:size],
		widePages:   attr.WidePages != 0,
		wideClasses: attr.WideClasses != 0,
	}
}

// net6Half follows an index to a direct value or the boundaries in a leaf.
func net6Half(words []uint32, shift byte, key uint64) uint32 {
	slot := words[key>>shift]
	for slot >= layout.Net6Child {
		shift -= 8
		slot = words[slot&layout.Net6Offset+uint32(byte(key>>shift))]
	}
	if slot < layout.Net6Leaf {
		return slot
	}
	leaf := words[slot&layout.Net6Offset:]
	for idx := range 2 {
		start := uint64(leaf[2*idx]) | uint64(leaf[2*idx+1])<<32
		if key < start {
			return leaf[4+idx]
		}
	}
	return leaf[6]
}

// net6Entry reads a narrow or wide entry of the join table.
func net6Entry(words []uint32, idx int, wide bool) uint32 {
	if wide {
		return words[idx]
	}
	return words[idx/2] >> (16 * (idx % 2)) & 0xffff
}

// Class returns the class of an address through its high half or the join
// table at the low half's column.
func (m Net6Classes) Class(key Net6Key) uint32 {
	value := net6Half(m.hi, m.hiShift, key.Hi)
	if value&classify.Net6RowMark == 0 {
		return value
	}
	row := int(value & layout.Net6Offset)
	column := int(net6Half(m.lo, m.loShift, key.Lo))
	page := net6Entry(m.directory, row*m.stride+column/net6PageSize, m.widePages)
	pageWords := net6PageSize
	if !m.wideClasses {
		pageWords /= 2
	}
	start := len(m.pool) - (int(page)+1)*pageWords
	return net6Entry(m.pool[start:], column%net6PageSize, m.wideClasses)
}
