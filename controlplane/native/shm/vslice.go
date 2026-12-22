package shm

// VMapExtent describes one contiguous backing block within a virtual slice,
// matching the shared-memory extent layout.
type VMapExtent struct {
	Block Ptr[byte]
	Bytes uint64
}

// VSlice describes a logical slice backed by zero, one, or several
// discontiguous shared-memory blocks.
//
// An empty descriptor holds no extents. A single-extent one stays unlinked
// from its configuration item and resolves to linear shared memory. A
// multi-extent one links into the item's list, and the dataplane reads it
// through a view mounted away from its extents. The back link is the word that
// points at a linked descriptor, in the list or in the descriptor before it,
// and nil otherwise.
//
// A self-relative pointer resolves only in a view that keeps its distance to
// its target. Every contiguous view lays a descriptor's extents back to back
// in list order, which keeps the distances within the descriptor, and linear
// memory keeps them only inside one block. Elements therefore hold no
// pointers or owned handles, except a self-relative pointer into the same
// descriptor written through a contiguous view. Other such data belongs in a
// Slice, whose one block keeps it valid.
type VSlice[T any] struct {
	Next        Ptr[VSlice[byte]]
	Back        Ptr[Ptr[VSlice[byte]]]
	Extents     Ptr[VMapExtent]
	ExtentCount uint64
	ElemLen     uint64
}
