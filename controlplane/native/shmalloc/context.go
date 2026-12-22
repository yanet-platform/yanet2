//go:build linux && (amd64 || arm64)

package shmalloc

import (
	"math/bits"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// ContextInit makes context a root memory context allocating from
// allocator.
func ContextInit(context *layout.MemoryContext, name string, allocator *layout.BlockAllocator) {
	context.BallocCount = 0
	context.BfreeCount = 0
	context.BallocSize = 0
	context.BfreeSize = 0
	context.BlockAllocator.Set(allocator)
	shm.CopyString(context.Name[:], name)
	context.Parent.Set(nil)
	context.FirstChild.Set(nil)
	context.NextSibling.Set(nil)
	context.Vmaps.Set(nil)
}

// ContextInitFrom makes context a child of parent, allocating from the
// parent's allocator, at the head of the parent's children.
//
// A child of a configuration item's context belongs to the item too, so the
// slices built from it link onto the item's list.
func ContextInitFrom(context, parent *layout.MemoryContext, name string) {
	context.BallocCount = 0
	context.BfreeCount = 0
	context.BallocSize = 0
	context.BfreeSize = 0
	allocator := parent.BlockAllocator.Get()
	context.BlockAllocator.Set(allocator)
	shm.CopyString(context.Name[:], name)
	context.Parent.Set(parent)
	context.FirstChild.Set(nil)
	context.Vmaps.Set(parent.Vmaps.Get())

	// Parent and child share the allocator, whose lock guards the tree.
	Lock(allocator)
	defer Unlock(allocator)
	context.NextSibling.Set(parent.FirstChild.Get())
	parent.FirstChild.Set(context)
}

// ContextFini unlinks context from its parent, detaches its children and
// zeroes it.
//
// A zeroed context is left as it is, so finalising twice, or a parent
// before its children, is safe.
func ContextFini(context *layout.MemoryContext) {
	allocator := context.BlockAllocator.Get()
	if allocator == nil {
		return
	}
	Lock(allocator)
	defer Unlock(allocator)
	if parent := context.Parent.Get(); parent != nil {
		cursor := &parent.FirstChild
		for child := cursor.Get(); child != nil; child = cursor.Get() {
			if child == context {
				cursor.Set(context.NextSibling.Get())
				break
			}
			cursor = &child.NextSibling
		}
	}
	for child := context.FirstChild.Get(); child != nil; {
		next := child.NextSibling.Get()
		child.Parent.Set(nil)
		child.NextSibling.Set(nil)
		child = next
	}
	*context = layout.MemoryContext{}
}

// ContextFiniMany finalises contexts of one allocator together, as
// memory_context_fini_many does.
//
// Each is left as ContextFini leaves it, in time linear in the contexts and
// their parents' children. A context already finalised, or named twice, is
// left as it is, and a parent may be finalised with its child in either
// order. Contexts of different allocators panic before any is touched.
func ContextFiniMany(contexts []*layout.MemoryContext) {
	var allocator *layout.BlockAllocator
	for _, context := range contexts {
		own := context.BlockAllocator.Get()
		if own != nil && allocator != nil && own != allocator {
			panic("shmalloc: finalising contexts of different allocators together")
		}
		if allocator == nil {
			allocator = own
		}
	}
	if allocator == nil {
		return
	}
	Lock(allocator)
	defer Unlock(allocator)

	// A cleared allocator marks a context for the sweep: no linked child
	// lacks one. The sweep stops once every marked context that was linked
	// is unlinked.
	linked := 0
	for _, context := range contexts {
		if context.BlockAllocator.Get() == nil {
			continue
		}
		if context.Parent.Get() != nil {
			linked++
		}
		context.BlockAllocator.Set(nil)
	}

	// Each parent is swept once: a child the sweep unlinks loses its parent,
	// so a later context under the same parent skips it.
	for _, context := range contexts {
		if linked == 0 {
			break
		}
		parent := context.Parent.Get()
		if parent == nil {
			continue
		}
		cursor := &parent.FirstChild
		for child := cursor.Get(); child != nil && linked > 0; child = cursor.Get() {
			if child.BlockAllocator.Get() == nil {
				cursor.Set(child.NextSibling.Get())
				child.Parent.Set(nil)
				linked--
			} else {
				cursor = &child.NextSibling
			}
		}
	}

	// Detach the children left, so their parent link never dangles.
	for _, context := range contexts {
		for child := context.FirstChild.Get(); child != nil; {
			next := child.NextSibling.Get()
			child.Parent.Set(nil)
			child.NextSibling.Set(nil)
			child = next
		}
	}
	for _, context := range contexts {
		*context = layout.MemoryContext{}
	}
}

// ContextAlloc returns a block of size bytes from the context's allocator
// and counts it against the context, or nil as Alloc does.
func ContextAlloc(context *layout.MemoryContext, size uintptr) unsafe.Pointer {
	allocator := context.BlockAllocator.Get()
	Lock(allocator)
	defer Unlock(allocator)
	return ContextAllocLocked(context, size)
}

// ContextAllocLocked is ContextAlloc for a caller holding the lock of the
// context's allocator.
func ContextAllocLocked(context *layout.MemoryContext, size uintptr) unsafe.Pointer {
	block := AllocLocked(context.BlockAllocator.Get(), size)
	if block == nil {
		return nil
	}
	atomic.AddUint64(&context.BallocCount, 1)
	atomic.AddUint64(&context.BallocSize, uint64(size))
	return block
}

// ContextFree returns a block ContextAlloc gave and counts it against the
// context; a nil block or a zero size is ignored.
func ContextFree(context *layout.MemoryContext, block unsafe.Pointer, size uintptr) {
	if block == nil || size == 0 {
		return
	}
	allocator := context.BlockAllocator.Get()
	Lock(allocator)
	defer Unlock(allocator)
	contextFree(context, block, size)
}

// ContextFreeLocked is ContextFree for a caller holding the lock of the
// context's allocator.
func ContextFreeLocked(context *layout.MemoryContext, block unsafe.Pointer, size uintptr) {
	if block == nil || size == 0 {
		return
	}
	contextFree(context, block, size)
}

// contextFree counts a block against the context and frees it, for a
// caller holding the allocator's lock with a block and a nonzero size.
func contextFree(context *layout.MemoryContext, block unsafe.Pointer, size uintptr) {
	atomic.AddUint64(&context.BfreeCount, 1)
	atomic.AddUint64(&context.BfreeSize, uint64(size))
	FreeLocked(context.BlockAllocator.Get(), block, size)
}

// ContextRealloc moves a block of oldSize bytes to a new one of newSize
// bytes, keeping the bytes both sizes cover, as memory_brealloc does.
//
// A zero newSize frees the block and returns nil; a zero oldSize only
// allocates. When no block of newSize is free, it returns nil and leaves
// the old block as it was.
func ContextRealloc(context *layout.MemoryContext, data unsafe.Pointer, oldSize, newSize uintptr) unsafe.Pointer {
	if newSize == 0 {
		ContextFree(context, data, oldSize)
		return nil
	}
	moved := ContextAlloc(context, newSize)
	if moved == nil {
		return nil
	}
	if oldSize != 0 {
		kept := min(oldSize, newSize)
		copy(unsafe.Slice((*byte)(moved), kept), unsafe.Slice((*byte)(data), kept))
		ContextFree(context, data, oldSize)
	}
	return moved
}

// AllocArray allocates count elements of T from a context, holding the
// bytes the allocator left, and reports whether it got them.
//
// No elements take no block.
func AllocArray[T any](context *layout.MemoryContext, count uint64) ([]T, bool) {
	if count == 0 {
		return nil, true
	}
	block := ContextAlloc(context, unsafe.Sizeof(*new(T))*uintptr(count))
	if block == nil {
		return nil, false
	}
	return unsafe.Slice((*T)(block), count), true
}

// FreeArray returns an array to a context at the size of its elements;
// an empty array is ignored.
func FreeArray[T any](context *layout.MemoryContext, array []T) {
	if len(array) == 0 {
		return
	}
	ContextFree(context, unsafe.Pointer(&array[0]), unsafe.Sizeof(array[0])*uintptr(len(array)))
}

// ExpandArray makes room for one more item at the end of an array that
// grows by doubling, as mem_array_expand_exp does, and reports whether it
// did.
//
// An array of no items, or of a power of two of them, is full: it moves to
// a block of twice its items, or of one item when it has none, keeping its
// items, and the array then names the new block. The count grows by one. A
// growth no free block serves leaves the array and the count as they were.
func ExpandArray[T any](context *layout.MemoryContext, array **T, count *uint64) bool {
	if *count&(*count-1) == 0 {
		itemSize := unsafe.Sizeof(**array)
		oldSize := itemSize * uintptr(*count)
		newSize := 2 * oldSize
		if newSize == 0 {
			newSize = itemSize
		}
		moved := ContextRealloc(context, unsafe.Pointer(*array), oldSize, newSize)
		if moved == nil {
			return false
		}
		*array = (*T)(moved)
	}
	*count++
	return true
}

// FreeExpArray returns an array ExpandArray grew to a context at the
// capacity it grew to, the power of two its count reached, as
// mem_array_free_exp does; an array of no items is ignored.
func FreeExpArray[T any](context *layout.MemoryContext, array *T, count uint64) {
	if count == 0 {
		return
	}
	capacity := uint64(1) << bits.Len64(count-1)
	ContextFree(context, unsafe.Pointer(array), unsafe.Sizeof(*array)*uintptr(capacity))
}

// AllocNode allocates a T followed by tail bytes from a context, holding
// the bytes the allocator left, or returns nil.
func AllocNode[T any](context *layout.MemoryContext, tail uintptr) *T {
	return (*T)(ContextAlloc(context, unsafe.Sizeof(*new(T))+tail))
}

// FreeNode returns a node followed by tail bytes to a context; a nil
// node is ignored.
func FreeNode[T any](context *layout.MemoryContext, node *T, tail uintptr) {
	if node == nil {
		return
	}
	ContextFree(context, unsafe.Pointer(node), unsafe.Sizeof(*node)+tail)
}
