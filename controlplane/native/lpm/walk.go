//go:build linux && (amd64 || arm64)

package lpm

import (
	"sort"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// pages are the pages of a built tree, read in place in the extents of
// its slice.
type pages struct {
	extents [][]layout.LpmPage
	// starts holds the index of the first page of every extent.
	starts []uint64
}

// pagesOf returns the pages of a built tree, none for a zeroed one.
//
// Every extent holds whole pages: one of a single block is as long as the
// slice, and those of several are whole backing pages.
func pagesOf(tree *layout.Lpm) pages {
	slice := pageSlice(tree)
	var read [][]layout.LpmPage
	var starts []uint64
	at := uint64(0)
	extents := extentsOf(slice)
	for idx := range extents {
		extent := &extents[idx]
		count := min(extent.Bytes/pageSize, slice.ElemLen-at)
		read = append(read, unsafe.Slice((*layout.LpmPage)(unsafe.Pointer(extent.Block.Get())), count))
		starts = append(starts, at)
		at += count
	}
	return pages{
		extents: read,
		starts:  starts,
	}
}

// page returns the page of that index.
func (m *pages) page(index uint64) *layout.LpmPage {
	extent := sort.Search(len(m.starts), func(idx int) bool {
		return m.starts[idx] > index
	}) - 1
	return &m.extents[extent][index-m.starts[extent]]
}

// Walk calls visit with every stretch of keys the tree of root page 0
// maps to one value, in ascending key order, one per run of neighbouring
// slots of a page that hold one value.
//
// The first and last key of a stretch come as slices of keySize bytes,
// valid only during the call; keySize is the size of the tree's keys.
// Keys no insert mapped come with InvalidValue, and a zeroed tree maps
// none.
func Walk(tree *layout.Lpm, keySize int, visit func(from, to []byte, value uint32)) {
	read := pagesOf(tree)
	read.Walk(keySize, visit)
}

// Walk visits the stretches of the whole key space, from the root page.
func (m *pages) Walk(keySize int, visit func(from, to []byte, value uint32)) {
	from := make([]byte, keySize)
	to := make([]byte, keySize)
	if len(m.extents) == 0 {
		for idx := range to {
			to[idx] = 0xff
		}
		visit(from, to, InvalidValue)
		return
	}
	m.walkPage(m.page(0), 0, from, to, visit)
}

// walkPage visits the stretches under one page, the key bytes before its
// hop already set in both keys.
func (m *pages) walkPage(current *layout.LpmPage, hop int, from, to []byte, visit func(from, to []byte, value uint32)) {
	for key := 0; key < len(current.Values); key++ {
		from[hop] = byte(key)
		value := current.Values[key]
		if value&valueFlag == 0 {
			to[hop] = byte(key)
			m.walkPage(m.page(uint64(value>>1)), hop+1, from, to, visit)
			continue
		}
		for key+1 < len(current.Values) && current.Values[key+1] == value {
			key++
		}
		to[hop] = byte(key)
		for rest := hop + 1; rest < len(from); rest++ {
			from[rest] = 0
			to[rest] = 0xff
		}
		visit(from, to, value>>1)
	}
}

// Ranges calls visit with every maximal run of keys the tree maps to one
// value, in ascending key order, over the whole key space.
//
// A run goes on across page boundaries for as long as neighbouring keys
// keep its value, and keys no insert mapped are skipped, so two runs of a
// value meet only across a gap or a run of another value. The first and
// last key of a run come as slices of keySize bytes, valid only during the
// call.
func Ranges(tree *layout.Lpm, keySize int, visit func(from, to []byte, value uint32)) {
	from := make([]byte, keySize)
	to := make([]byte, keySize)
	value := InvalidValue
	Walk(tree, keySize, func(stretchFrom, stretchTo []byte, stretchValue uint32) {
		if stretchValue != value {
			if value != InvalidValue {
				visit(from, to, value)
			}
			value = stretchValue
			copy(from, stretchFrom)
		}
		copy(to, stretchTo)
	})
	if value != InvalidValue {
		visit(from, to, value)
	}
}
