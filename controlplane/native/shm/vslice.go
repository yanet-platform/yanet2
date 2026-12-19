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
// from its owning entity and resolves to linear shared memory without
// remapping. A multi-extent one links into its owning entity, and the
// dataplane reads it through a virtual alias mounted at other addresses than
// its extents. Elements therefore hold no relative pointers, raw pointers or
// owned handles. Such data belongs in a Slice, whose one block keeps it valid.
type VSlice[T any] struct {
	Next        Ptr[VSlice[byte]]
	Extents     Ptr[VMapExtent]
	ExtentCount uint64
	TotalBytes  uint64
	ElemLen     uint64
}
