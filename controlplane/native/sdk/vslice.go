//go:build linux && (amd64 || arm64)

package sdk

import (
	"cmp"
	"fmt"
	"iter"
	"math"
	"math/bits"
	"slices"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// MappedVSlice holds a scoped contiguous Go view over a virtual slice.
//
// Nothing derived from the returned slice may be used after closing the view.
type MappedVSlice[T any] struct {
	slice  []T
	region *zone.MappedRegion
}

// Slice returns the contiguous Go slice spanning all logical elements.
func (m *MappedVSlice[T]) Slice() []T {
	return m.slice
}

// Close releases any temporary virtual mapping created for a multi-extent
// descriptor.
//
// Empty and single-extent views perform no system calls. Repeated calls do
// nothing.
func (m *MappedVSlice[T]) Close() error {
	m.slice = nil
	region := m.region
	m.region = nil
	if region == nil {
		return nil
	}
	return region.Close()
}

// maxExtents is the most extents one table holds, itself a single block.
const maxExtents = shmalloc.MaxSize / uint64(unsafe.Sizeof(shm.VMapExtent{}))

// The largest block and a full extent table fit the 32-bit words of an extent.
const (
	_ = uint32(shmalloc.MaxSize)
	_ = uint32(maxExtents)
)

// BuildContext is what slices are built from: the memory context they allocate
// from and the virtual slice list of the configuration item they belong to.
//
// It lives in Go memory only and is passed by value. It comes from an item, so
// one item's memory never pairs with another's list. The zero value belongs to
// no item, and a build from it is refused.
type BuildContext struct {
	memory *layout.MemoryContext
	vmaps  *layout.ShmVmapList
}

// ForEntity returns the build context of an initialized module, object or
// device, which allocates from the item's own memory context.
func ForEntity(entity *layout.CpEntity) BuildContext {
	return BuildContext{memory: &entity.MemoryContext, vmaps: &entity.Vmaps}
}

// InitChild initializes a memory context under this one, with the given name,
// and returns the build context of the same item that allocates from it.
//
// The build context must come from an item, since the zero value has no memory
// context to put the child under. The caller finalises the child after it
// frees the slices built from it.
func (m BuildContext) InitChild(context *layout.MemoryContext, name string) BuildContext {
	shmalloc.ContextInitFrom(context, m.memory, name)
	return BuildContext{memory: context, vmaps: m.vmaps}
}

// errZeroBuildContext refuses a build from the zero build context.
func errZeroBuildContext() error {
	return fmt.Errorf("%w: a zero build context belongs to no configuration item", ErrInvalidArgument)
}

// BuildZeroedVSlice initializes a fresh descriptor in its final shared-memory
// location with the requested number of zeroed elements.
//
// A request takes one linear block when it fits a backing page, or when
// page-aligned extents would charge no fewer pages than that block. The
// dataplane then never remaps it. Any other request, or one whose block no
// free memory serves, splits greedily into power-of-two extents of whole
// pages.
//
// The descriptor links onto the list of its configuration item for the
// lifetime of the slice, through which the dataplane gives the slice its
// address when it first takes the item. An item therefore has all its slices
// built before it is published. A later one has no address there.
//
// A zero build context is refused with ErrInvalidArgument for any length,
// since no dataplane would map the slice. An item whose dataplane maps no
// slices, or has pages too large to split a slice at, takes only requests that
// fit a single block, and a larger one is refused as invalid configuration
// input. Elements follow the payload rule of the virtual slice descriptor. A
// failed build leaves the descriptor empty and returns every allocated byte to
// the memory context. Builds and frees of one item's slices, through any of
// its contexts, share an unlocked list and must not run concurrently.
func (m BuildContext) BuildZeroedVSlice[T any](field *shm.VSlice[T], elemLen uint64) error {
	if field == nil {
		return fmt.Errorf("%w: missing target descriptor", ErrInvalidArgument)
	}
	*field = shm.VSlice[T]{}
	if m.memory == nil {
		return errZeroBuildContext()
	}
	if elemLen == 0 {
		return nil
	}

	elementSize := uint64(unsafe.Sizeof(*new(T)))
	if elementSize == 0 || elemLen > math.MaxUint64/elementSize {
		return fmt.Errorf(
			"%w: invalid virtual slice of %d elements of %d bytes",
			ErrInvalidArgument,
			elemLen,
			elementSize,
		)
	}
	rawBytes := elemLen * elementSize

	descriptor := (*layout.ShmVmapDesc)(unsafe.Pointer(field))
	pageSize := m.vmaps.PageSize
	splittable := splitsAt(pageSize)
	if !splittable && rawBytes > shmalloc.MaxSize {
		return errPastOneBlock(rawBytes)
	}
	if !splittable || singleBlockFits(rawBytes, pageSize) {
		if block := shmalloc.ContextAlloc(m.memory, uintptr(rawBytes)); block != nil {
			return m.fill(descriptor, []extentBlock{{block, rawBytes}}, elemLen)
		}
		if !splittable || rawBytes <= pageSize {
			return shmalloc.ErrNoMemory
		}
	}
	return m.buildSplit(descriptor, rawBytes, elemLen)
}

// BuildRecordStore builds a byte slice of fixed-width records on an
// independently mounted list.
//
// A mapped record may span backing blocks. Without a usable mapping
// granularity, only whole records fit each block. Those stores stay off
// the mount list and both processes address the backing blocks directly.
func BuildRecordStore(memory *layout.MemoryContext, list *layout.ShmVmapList, target *layout.ShmVmapDesc, count, width uint32) error {
	if count == 0 || width == 0 {
		return fmt.Errorf("%w: empty record store", ErrInvalidArgument)
	}
	// Without remapping, keep a power-of-two prefix and its tail in
	// separate allocations when rounding the total would waste a block.
	size := uint64(count) * uint64(width)
	prefix := uint64(1) << (bits.Len32(count) - 1)
	perBlock := min(prefix, uint64(shmalloc.MaxSize)/uint64(width))
	m := BuildContext{memory: memory}
	if splitsAt(list.PageSize) || perBlock == uint64(count) {
		m.vmaps = list
		return m.BuildZeroedVSlice((*shm.VSlice[byte])(unsafe.Pointer(target)), size)
	}

	if perBlock == 0 || (uint64(count)-1)/perBlock >= maxExtents {
		return errPastOneBlock(size)
	}
	var blocks []extentBlock
	for remaining := size; remaining > 0; {
		length := min(remaining, perBlock*uint64(width))
		block := shmalloc.ContextAlloc(memory, uintptr(length))
		if block == nil {
			m.freeBlocks(blocks)
			return shmalloc.ErrNoMemory
		}
		blocks = append(blocks, extentBlock{block, length})
		remaining -= length
	}
	return m.fill(target, blocks, size)
}

// ChargeVSlice returns the bytes BuildZeroedVSlice takes from the
// allocator's free lists for count values of T when every block it asks for
// is free: the block or extents and the extent table. The page size is the
// one the dataplane splits slices at, its VmapPageSize, and zero for one
// that maps none. It refuses the counts BuildZeroedVSlice refuses under that
// page size, with the same errors.
func ChargeVSlice[T any](count, pageSize uint64) (uint64, error) {
	if count == 0 {
		return 0, nil
	}
	elementSize := uint64(unsafe.Sizeof(*new(T)))
	if elementSize == 0 || count > math.MaxUint64/elementSize {
		return 0, fmt.Errorf("%w: invalid virtual slice of %d elements of %d bytes", ErrInvalidArgument, count, elementSize)
	}
	rawBytes := count * elementSize
	extent := uint64(unsafe.Sizeof(shm.VMapExtent{}))
	if !splitsAt(pageSize) || singleBlockFits(rawBytes, pageSize) {
		if rawBytes > shmalloc.MaxSize {
			return 0, errPastOneBlock(rawBytes)
		}
		return uint64(shmalloc.Charge(uintptr(rawBytes)) + shmalloc.Charge(uintptr(extent))), nil
	}
	if rawBytes > math.MaxUint64-(pageSize-1) {
		return 0, fmt.Errorf("%w: virtual slice byte length overflow", ErrInvalidArgument)
	}
	needBytes := alignUp(rawBytes, pageSize)
	extents := needBytes/shmalloc.MaxSize + uint64(bits.OnesCount64(needBytes%shmalloc.MaxSize))
	if extents > maxExtents {
		return 0, fmt.Errorf("%w: %d bytes need more extents than one extent table holds", ErrInvalidArgument, needBytes)
	}
	return needBytes + uint64(shmalloc.Charge(uintptr(extents*extent))), nil
}

// errPastOneBlock refuses a slice larger than one block where slices cannot
// split.
//
// It is the one limit on a length that a configuration can reach, the others
// lying past any address space, so it is invalid configuration input as well.
func errPastOneBlock(rawBytes uint64) error {
	return fmt.Errorf(
		"%w: %w: %d bytes exceed one block and the dataplane maps no multi-extent slices",
		cpconfig.ErrInvalidInput, ErrInvalidArgument, rawBytes,
	)
}

// splitsAt reports whether slices split into extents of whole pages of that
// size.
//
// A dataplane that maps no slices publishes none, and extents of pages beyond
// the allocator's alignment guarantee could not be mapped.
func splitsAt(pageSize uint64) bool {
	return pageSize != 0 && pageSize&(pageSize-1) == 0 && pageSize <= shmalloc.MaxAlign
}

// singleBlockFits reports whether one block serves a request at no more
// pages than page-aligned extents would take.
//
// Both charges are whole pages past the first page, so a split that saves
// anything saves at least one page.
func singleBlockFits(rawBytes, pageSize uint64) bool {
	if rawBytes <= pageSize {
		return true
	}
	if rawBytes > shmalloc.MaxSize {
		return false
	}
	return alignUp(rawBytes, pageSize) == uint64(shmalloc.Charge(uintptr(rawBytes)))
}

// alignUp rounds a byte count up to a power-of-two page size, which the
// caller checks cannot overflow.
func alignUp(bytes, pageSize uint64) uint64 {
	return (bytes + pageSize - 1) &^ (pageSize - 1)
}

// extentBlock is one allocated backing block of a descriptor being built.
type extentBlock struct {
	Pointer unsafe.Pointer
	Bytes   uint64
}

// freeBlocks returns built blocks to the memory context.
func (m BuildContext) freeBlocks(blocks []extentBlock) {
	for _, block := range slices.Backward(blocks) {
		shmalloc.ContextFree(m.memory, block.Pointer, uintptr(block.Bytes))
	}
}

// fill zeroes the blocks and records them in a fresh extent table.
// It links the descriptor when there is a mount list and frees the
// blocks if it cannot allocate the table.
func (m BuildContext) fill(descriptor *layout.ShmVmapDesc, blocks []extentBlock, elemLen uint64) error {
	extents, ok := shmalloc.AllocArray[layout.ShmVmapExtent](m.memory, uint64(len(blocks)))
	if !ok {
		m.freeBlocks(blocks)
		return shmalloc.ErrNoMemory
	}
	clear(extents)
	for idx, block := range blocks {
		clear(unsafe.Slice((*byte)(block.Pointer), block.Bytes))
		extents[idx].Block.Set((*byte)(block.Pointer))
		extents[idx].Bytes = uint32(block.Bytes)
	}
	extents[0].ExtentCount = uint32(len(extents))
	descriptor.Extents.Set(&extents[0])
	descriptor.ElemLen = elemLen
	if m.vmaps != nil {
		linkDescriptor(m.vmaps, descriptor)
	}
	return nil
}

// buildSplit decomposes a request into power-of-two extents aligned to the
// item's page size and builds the descriptor over them.
//
// Each extent takes the largest block that fits the rest of the request,
// falling back to smaller blocks down to one page when larger ones run out.
// The extents are listed in address order, so blocks that follow one another
// in shared memory map with one call. Any order of the fresh zeroed blocks
// makes a valid view, since every extent spans whole pages.
func (m BuildContext) buildSplit(descriptor *layout.ShmVmapDesc, rawBytes, elemLen uint64) error {
	pageSize := m.vmaps.PageSize
	if rawBytes > math.MaxUint64-(pageSize-1) {
		return fmt.Errorf("%w: virtual slice byte length overflow", ErrInvalidArgument)
	}
	needBytes := alignUp(rawBytes, pageSize)
	minExtents := needBytes / shmalloc.MaxSize
	if needBytes%shmalloc.MaxSize != 0 {
		minExtents++
	}
	if minExtents > maxExtents {
		return fmt.Errorf(
			"%w: %d bytes need more extents than one extent table holds",
			ErrInvalidArgument,
			needBytes,
		)
	}

	// Cap the initial bookkeeping so an unfulfillable request fails before
	// it exhausts the Go heap.
	blocks := make([]extentBlock, 0, min(minExtents, 1024))
	remaining := needBytes
	size := uint64(shmalloc.MaxSize)
	for remaining > 0 {
		if uint64(len(blocks)) >= maxExtents {
			m.freeBlocks(blocks)
			return fmt.Errorf("%w: extent count exceeds one extent table", ErrInvalidArgument)
		}
		for size > remaining && size > pageSize {
			size >>= 1
		}
		block := shmalloc.ContextAlloc(m.memory, uintptr(size))
		if block == nil {
			if size == pageSize {
				m.freeBlocks(blocks)
				return shmalloc.ErrNoMemory
			}
			size >>= 1
			continue
		}
		blocks = append(blocks, extentBlock{block, size})
		remaining -= size
	}
	slices.SortFunc(blocks, func(a, b extentBlock) int {
		return cmp.Compare(uintptr(a.Pointer), uintptr(b.Pointer))
	})
	return m.fill(descriptor, blocks, elemLen)
}

// linkDescriptor puts an unlinked descriptor at the head of its item's list.
func linkDescriptor(list *layout.ShmVmapList, descriptor *layout.ShmVmapDesc) {
	next := list.First.Get()
	descriptor.Next.Set(next)
	if next != nil {
		next.Back.Set(&descriptor.Next)
	}
	descriptor.Back.Set(&list.First)
	list.First.Set(descriptor)
}

// unlinkDescriptor takes a descriptor out of the list it links onto, or
// leaves an unlinked one as it is.
//
// The link before it is all an unlink needs, so it takes constant time.
func unlinkDescriptor(descriptor *layout.ShmVmapDesc) {
	link := descriptor.Back.Get()
	if link == nil {
		return
	}
	next := descriptor.Next.Get()
	link.Set(next)
	if next != nil {
		next.Back.Set(link)
	}
}

// FreeVSlice takes a descriptor off its item's list, returns every backing
// block and the extent table to the memory context the slice was built from,
// and clears the descriptor.
//
// An empty descriptor is left as it is, so freeing twice is safe. The caller
// frees the slice before it finalises the context and the item, and ensures no
// dataplane worker can still access it. Frees and builds of one item's slices,
// through any of its contexts, must not run concurrently.
func FreeVSlice[T any](ctx *layout.MemoryContext, field *shm.VSlice[T]) {
	unlinkDescriptor((*layout.ShmVmapDesc)(unsafe.Pointer(field)))
	extents := field.ExtentTable()
	for idx := len(extents) - 1; idx >= 0; idx-- {
		block := unsafe.Pointer(extents[idx].Block.Get())
		shmalloc.ContextFree(ctx, block, uintptr(extents[idx].Bytes))
	}
	shmalloc.FreeArray(ctx, extents)
	*field = shm.VSlice[T]{}
}

// TruncateVSlice keeps the compact prefix at its final descriptor address.
// The slice must be unpublished, with no mapped views or borrowed cells.
//
// Truncation releases trailing blocks where possible. If a smaller
// allocation fails, the original storage still fits the shorter slice.
// A length at least as large as the current length leaves it unchanged.
func TruncateVSlice[T any](context *layout.MemoryContext, cells *shm.VSlice[T], count uint64) {
	if count >= cells.ElemLen {
		return
	}
	if count == 0 {
		FreeVSlice(context, cells)
		return
	}
	cells.ElemLen = count
	extents := cells.ExtentTable()
	remaining := uintptr(count) * unsafe.Sizeof(*new(T))
	keep := 1
	for remaining > uintptr(extents[keep-1].Bytes) {
		remaining -= uintptr(extents[keep-1].Bytes)
		keep++
	}
	if keep < len(extents) {
		prefix, ok := shmalloc.AllocArray[shm.VMapExtent](context, uint64(keep))
		if !ok {
			return
		}
		for idx := range prefix {
			prefix[idx].Block.Set(extents[idx].Block.Get())
			prefix[idx].Bytes = extents[idx].Bytes
			prefix[idx].ExtentCount = 0
		}
		prefix[0].ExtentCount = uint32(keep)
		cells.Extents.Set(&prefix[0])
		for idx := keep; idx < len(extents); idx++ {
			shmalloc.ContextFree(context, unsafe.Pointer(extents[idx].Block.Get()), uintptr(extents[idx].Bytes))
		}
		shmalloc.FreeArray(context, extents)
		extents = prefix
	}
	// A multi-extent mapping requires whole aligned pages.
	if keep == 1 && shmalloc.Charge(remaining) < shmalloc.Charge(uintptr(extents[0].Bytes)) {
		block := shmalloc.ContextRealloc(context, unsafe.Pointer(extents[0].Block.Get()), uintptr(extents[0].Bytes), remaining)
		if block != nil {
			extents[0].Block.Set((*byte)(block))
			extents[0].Bytes = uint32(remaining)
		}
	}
}

// VSliceExtents iterates over the elements of each extent of a slice, in
// order, in linear shared memory, the last extent cut at the slice's length.
//
// It serves elements that never cross an extent bound: those of a slice in
// one block, and those whose size divides the dataplane's page size. An empty
// descriptor yields nothing.
func VSliceExtents[T any](field *shm.VSlice[T]) iter.Seq[[]T] {
	return func(yield func([]T) bool) {
		extents := field.ExtentTable()
		rest := field.ElemLen
		for idx := range extents {
			count := min(uint64(extents[idx].Bytes)/uint64(unsafe.Sizeof(*new(T))), rest)
			if !yield(unsafe.Slice((*T)(unsafe.Pointer(extents[idx].Block.Get())), count)) {
				return
			}
			rest -= count
		}
	}
}

// MapVSlice opens a scoped contiguous Go slice over a descriptor.
//
// Empty descriptors return an empty view without remapping. Single-extent
// descriptors return a direct view over linear shared memory whose close is a
// no-op. Multi-extent descriptors create a temporary shared mapping through
// the dataplane instance's backing storage file, which closing the view
// releases. Elements follow the payload rule of the virtual slice
// descriptor. A self-relative pointer written through the view into the same
// slice resolves in the dataplane's view too. One into any other memory is
// not guaranteed to.
//
// A descriptor or instance that cannot describe the slice refuses with
// ErrInvalidArgument. A failed mapping returns the system call error. Neither
// leaves a mapping behind.
func MapVSlice[T any](instance *zone.Instance, field *shm.VSlice[T]) (*MappedVSlice[T], error) {
	if field == nil {
		return nil, fmt.Errorf("%w: missing descriptor", ErrInvalidArgument)
	}
	if field.ElemLen == 0 {
		return &MappedVSlice[T]{}, nil
	}

	elementSize := uint64(unsafe.Sizeof(*new(T)))
	if elementSize == 0 || field.ElemLen > math.MaxUint64/elementSize {
		return nil, fmt.Errorf(
			"%w: %d elements of %d bytes",
			ErrInvalidArgument,
			field.ElemLen,
			elementSize,
		)
	}
	needBytes := field.ElemLen * elementSize
	extents := field.ExtentTable()
	if len(extents) == 0 {
		return nil, fmt.Errorf("%w: descriptor without extents holds no %d-byte slice", ErrInvalidArgument, needBytes)
	}

	if len(extents) == 1 {
		block := extents[0].Block.Get()
		if block == nil || uint64(extents[0].Bytes) < needBytes {
			return nil, fmt.Errorf("%w: single extent holds no %d-byte slice", ErrInvalidArgument, needBytes)
		}
		return &MappedVSlice[T]{
			slice: unsafe.Slice((*T)(unsafe.Pointer(block)), field.ElemLen),
		}, nil
	}

	if instance == nil {
		return nil, fmt.Errorf("%w: multi-extent mapping requires an instance", ErrInvalidArgument)
	}
	region, err := instance.MapExtents(
		unsafe.Slice((*layout.ShmVmapExtent)(unsafe.Pointer(&extents[0])), len(extents)),
	)
	if err != nil {
		return nil, fmt.Errorf("map %d extents: %w", len(extents), err)
	}
	if uint64(len(region.Bytes())) < needBytes {
		_ = region.Close()
		return nil, fmt.Errorf("%w: extents hold no %d-byte slice", ErrInvalidArgument, needBytes)
	}
	return &MappedVSlice[T]{
		slice:  unsafe.Slice((*T)(unsafe.Pointer(&region.Bytes()[0])), field.ElemLen),
		region: region,
	}, nil
}
