//go:build linux && (amd64 || arm64)

package sdk

import (
	"cmp"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"sync/atomic"
	"unsafe"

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

// BuildZeroedVSlice initializes a fresh descriptor in its final shared-memory
// location with the requested number of zeroed elements.
//
// A request takes one linear block when it fits a backing page, or when
// page-aligned extents would charge no fewer pages than that block. The
// descriptor then stays unlinked from the owning entity and the dataplane
// never remaps it. Any other request, or one whose block no free memory
// serves, splits greedily into power-of-two extents of whole pages, links
// onto the entity and gives the entity a fresh mapping identifier. Splitting
// follows the mapping policy the dataplane publishes to the entity's agent,
// so an entity without one takes only requests that fit a single block.
// Elements follow the payload rule of the virtual slice descriptor. A failed
// build leaves the descriptor empty and returns every allocated byte to the
// allocation context.
func BuildZeroedVSlice[T any](
	ctx *layout.MemoryContext,
	entity *layout.CpEntity,
	field *shm.VSlice[T],
	elemLen uint64,
) error {
	if ctx == nil || field == nil {
		return fmt.Errorf("%w: missing memory context or target descriptor", ErrInvalidArgument)
	}
	*field = shm.VSlice[T]{}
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

	pageSize, cp, splittable := vmapPolicy(entity)
	if !splittable && rawBytes > shmalloc.MaxSize {
		return fmt.Errorf(
			"%w: %d bytes exceed one block and the dataplane maps no multi-extent slices",
			ErrInvalidArgument,
			rawBytes,
		)
	}
	if !splittable || singleBlockFits(rawBytes, pageSize) {
		if block := shmalloc.ContextAlloc(ctx, uintptr(rawBytes)); block != nil {
			return fillVSlice(ctx, field, []extentBlock{{block, rawBytes}}, elemLen)
		}
		if !splittable || rawBytes <= pageSize {
			return shmalloc.ErrNoMemory
		}
	}
	return buildSplitVSlice(ctx, entity, cp, field, rawBytes, elemLen, pageSize)
}

// ChargeVSlice returns the bytes BuildZeroedVSlice takes from the
// allocator's free lists for count values of T when every block it asks for
// is free: the block or extents and the extent table. The page size is the
// one the entity's dataplane splits slices at, its VmapPageSize, and zero
// for an entity that maps none. It refuses the counts BuildZeroedVSlice
// refuses under that page size.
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
	splittable := pageSize != 0 && pageSize&(pageSize-1) == 0 && pageSize <= shmalloc.MaxAlign
	if !splittable || singleBlockFits(rawBytes, pageSize) {
		if rawBytes > shmalloc.MaxSize {
			return 0, fmt.Errorf("%w: %d bytes exceed one block and the dataplane maps no multi-extent slices", ErrInvalidArgument, rawBytes)
		}
		return uint64(shmalloc.Charge(uintptr(rawBytes)) + shmalloc.Charge(uintptr(extent))), nil
	}
	if rawBytes > math.MaxUint64-(pageSize-1) {
		return 0, fmt.Errorf("%w: virtual slice byte length overflow", ErrInvalidArgument)
	}
	needBytes := alignUp(rawBytes, pageSize)
	extents := needBytes/shmalloc.MaxSize + uint64(bits.OnesCount64(needBytes%shmalloc.MaxSize))
	if extents > shmalloc.MaxSize/extent {
		return 0, fmt.Errorf("%w: %d bytes need more extents than one extent table holds", ErrInvalidArgument, needBytes)
	}
	return needBytes + uint64(shmalloc.Charge(uintptr(extents*extent))), nil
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

// freeExtentBlocks returns built blocks to the allocation context.
func freeExtentBlocks(ctx *layout.MemoryContext, blocks []extentBlock) {
	for _, block := range slices.Backward(blocks) {
		shmalloc.ContextFree(ctx, block.Pointer, uintptr(block.Bytes))
	}
}

// fillVSlice zeroes the blocks and records them in a fresh extent table, or
// frees them when no table can be allocated.
func fillVSlice[T any](
	ctx *layout.MemoryContext,
	field *shm.VSlice[T],
	blocks []extentBlock,
	elemLen uint64,
) error {
	extents, ok := shmalloc.AllocArray[shm.VMapExtent](ctx, uint64(len(blocks)))
	if !ok {
		freeExtentBlocks(ctx, blocks)
		return shmalloc.ErrNoMemory
	}
	for idx, block := range blocks {
		clear(unsafe.Slice((*byte)(block.Pointer), block.Bytes))
		extents[idx].Block.Set((*byte)(block.Pointer))
		extents[idx].Bytes = block.Bytes
	}
	field.Extents.Set(&extents[0])
	field.ExtentCount = uint64(len(blocks))
	field.ElemLen = elemLen
	return nil
}

// buildSplitVSlice decomposes a request into page-aligned power-of-two
// extents and links the descriptor onto its owning entity.
//
// Each extent takes the largest block that fits the rest of the request,
// falling back to smaller blocks down to one page when larger ones run out.
// The extents are listed in address order, so blocks that follow one another
// in shared memory map with one call. Any order of the fresh zeroed blocks
// makes a valid view, since every extent spans whole pages.
func buildSplitVSlice[T any](
	ctx *layout.MemoryContext,
	entity *layout.CpEntity,
	cp *layout.CpConfig,
	field *shm.VSlice[T],
	rawBytes uint64,
	elemLen uint64,
	pageSize uint64,
) error {
	if rawBytes > math.MaxUint64-(pageSize-1) {
		return fmt.Errorf("%w: virtual slice byte length overflow", ErrInvalidArgument)
	}
	needBytes := alignUp(rawBytes, pageSize)
	maxExtents := uint64(shmalloc.MaxSize) / uint64(unsafe.Sizeof(shm.VMapExtent{}))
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
			freeExtentBlocks(ctx, blocks)
			return fmt.Errorf("%w: extent count exceeds one extent table", ErrInvalidArgument)
		}
		for size > remaining && size > pageSize {
			size >>= 1
		}
		block := shmalloc.ContextAlloc(ctx, uintptr(size))
		if block == nil {
			if size == pageSize {
				freeExtentBlocks(ctx, blocks)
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
	if err := fillVSlice(ctx, field, blocks, elemLen); err != nil {
		return err
	}

	// A block freed concurrently may serve the whole request, which then
	// needs no mapping.
	if len(blocks) > 1 {
		descriptor := (*layout.ShmVmapDesc)(unsafe.Pointer(field))
		descriptor.Next.Set(entity.Vmaps.Get())
		entity.Vmaps.Set(descriptor)
		entity.VmapExtentCount += uint64(len(blocks))
		entity.VmapId = atomic.AddUint64(&cp.NextVmapId, 1)
	}
	return nil
}

// vmapPolicy returns the page size multi-extent slices split at and the
// control-plane zone issuing their entity identifiers.
//
// It reports false when the entity's agent publishes no dataplane policy or
// the dataplane maps no multi-extent slices, as with backing pages beyond
// the allocator's alignment guarantee.
func vmapPolicy(entity *layout.CpEntity) (uint64, *layout.CpConfig, bool) {
	if entity == nil {
		return 0, nil, false
	}
	owner := entity.Agent.Get()
	if owner == nil {
		return 0, nil, false
	}
	dp, cp := owner.DpConfig.Get(), owner.CpConfig.Get()
	if dp == nil || cp == nil {
		return 0, nil, false
	}
	pageSize := dp.VmapPageSize
	if pageSize == 0 || pageSize&(pageSize-1) != 0 || pageSize > shmalloc.MaxAlign {
		return 0, nil, false
	}
	return pageSize, cp, true
}

// unlinkVmapDescriptor removes a descriptor from its owning entity's list and
// extent count, so an unpublished entity stays publishable after freeing one
// of its slices.
//
// An entity left with other descriptors takes a fresh mapping identifier,
// since the dataplane reuses a mount only for the exact descriptor set its
// identifier names. An entity left with none drops its identifier. Reports
// whether the descriptor was found and removed.
func unlinkVmapDescriptor(entity *layout.CpEntity, target *layout.ShmVmapDesc, extentCount uint64) bool {
	if entity == nil || target == nil {
		return false
	}
	var prev *layout.ShmVmapDesc
	for curr := entity.Vmaps.Get(); curr != nil; curr = curr.Next.Get() {
		if curr != target {
			prev = curr
			continue
		}
		next := curr.Next.Get()
		var cp *layout.CpConfig
		if next != nil || prev != nil {
			if cp = vmapCounter(entity); cp == nil {
				return false
			}
		}
		if prev == nil {
			entity.Vmaps.Set(next)
		} else {
			prev.Next.Set(next)
		}
		entity.VmapExtentCount -= min(extentCount, entity.VmapExtentCount)
		if cp == nil {
			entity.VmapId = 0
			entity.VmapExtentCount = 0
		} else {
			entity.VmapId = atomic.AddUint64(&cp.NextVmapId, 1)
		}
		return true
	}
	return false
}

// vmapCounter returns the control-plane zone issuing the entity's mapping
// identifiers, or nil when the entity has no attached agent.
func vmapCounter(entity *layout.CpEntity) *layout.CpConfig {
	owner := entity.Agent.Get()
	if owner == nil {
		return nil
	}
	return owner.CpConfig.Get()
}

// FreeVSlice returns every backing block and the extent table to the
// allocation context, unlinks a multi-extent descriptor from its owning entity,
// and clears the descriptor.
//
// Empty and single-extent descriptors are handled without requiring an owner,
// and repeated calls do nothing. A multi-extent descriptor requires the entity
// that links it, and an entity keeping other descriptors also requires its
// agent to issue a fresh mapping identifier. Otherwise the free refuses with
// ErrInvalidArgument without modifying the descriptor or freeing storage. The
// caller must ensure no dataplane worker can still access the slice.
func FreeVSlice[T any](ctx *layout.MemoryContext, entity *layout.CpEntity, field *shm.VSlice[T]) error {
	if field == nil {
		return nil
	}
	if field.ExtentCount > 1 {
		if !unlinkVmapDescriptor(entity, (*layout.ShmVmapDesc)(unsafe.Pointer(field)), field.ExtentCount) {
			return fmt.Errorf("%w: multi-extent virtual slice is not linked on an entity with an agent", ErrInvalidArgument)
		}
	}
	if start := field.Extents.Get(); start != nil && field.ExtentCount > 0 {
		extents := unsafe.Slice(start, field.ExtentCount)
		for idx := len(extents) - 1; idx >= 0; idx-- {
			block := unsafe.Pointer(extents[idx].Block.Get())
			shmalloc.ContextFree(ctx, block, uintptr(extents[idx].Bytes))
		}
		shmalloc.FreeArray(ctx, extents)
	}
	*field = shm.VSlice[T]{}
	return nil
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
	if field.ExtentCount == 0 || field.Extents.IsNil() {
		return nil, fmt.Errorf("%w: descriptor without extents holds no %d-byte slice", ErrInvalidArgument, needBytes)
	}

	if field.ExtentCount == 1 {
		extent := field.Extents.Get()
		block := extent.Block.Get()
		if block == nil || extent.Bytes < needBytes {
			return nil, fmt.Errorf("%w: single extent holds no %d-byte slice", ErrInvalidArgument, needBytes)
		}
		return &MappedVSlice[T]{
			slice: unsafe.Slice((*T)(unsafe.Pointer(block)), field.ElemLen),
		}, nil
	}

	if instance == nil {
		return nil, fmt.Errorf("%w: multi-extent mapping requires an instance", ErrInvalidArgument)
	}
	extents := unsafe.Slice(
		(*layout.ShmVmapExtent)(unsafe.Pointer(field.Extents.Get())),
		field.ExtentCount,
	)
	region, err := instance.MapExtents(extents)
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
