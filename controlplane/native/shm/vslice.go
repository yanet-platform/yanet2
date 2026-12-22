package shm

import "unsafe"

// VMapExtent describes one contiguous backing block within a virtual slice,
// matching the shared-memory extent layout.
//
// The first extent of a table holds the number of extents in the table, and
// the others zero.
type VMapExtent struct {
	Block       Ptr[byte]
	Bytes       uint32
	ExtentCount uint32
}

// VSlice describes a logical slice backed by zero, one, or several
// discontiguous shared-memory blocks.
//
// An empty descriptor holds no extents and links to nothing. Any other links
// into the list of its configuration item. The back link is the word that
// points at a linked descriptor, in the list or in the descriptor before it,
// and nil otherwise.
//
// The last word is the dataplane's, which keeps the address of the first
// element there while it holds the item: in linear shared memory for a single
// extent, and in a view mounted away from the extents for several. This
// process never follows it.
//
// A self-relative pointer resolves only in a view that keeps its distance to
// its target. Every contiguous view lays a descriptor's extents back to back
// in list order, which keeps the distances within the descriptor, and linear
// memory keeps them only inside one block. Elements therefore hold no
// pointers or owned handles, except a self-relative pointer into the same
// descriptor written through a contiguous view. Other such data belongs in a
// Slice, whose one block keeps it valid.
type VSlice[T any] struct {
	Next    Ptr[VSlice[byte]]
	Back    Ptr[Ptr[VSlice[byte]]]
	Extents Ptr[VMapExtent]
	ElemLen uint64
	AbsView Local
}

// ExtentTable returns the extents of the slice in place, none for an empty
// one.
func (m *VSlice[T]) ExtentTable() []VMapExtent {
	first := m.Extents.Get()
	if first == nil {
		return nil
	}
	return unsafe.Slice(first, first.ExtentCount)
}
