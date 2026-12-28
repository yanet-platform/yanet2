//go:build linux && (amd64 || arm64)

package decision

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Commit writes the graph header and levels into a single virtual slice.
// The header records the class counts and the length of each level in words.
func (m *Graph) Commit(target *layout.AclGraphConfig, entity *layout.CpEntity, name string) error {
	context := shmalloc.AllocNode[layout.MemoryContext](&entity.MemoryContext, 0)
	if context == nil {
		return fmt.Errorf("graph %q: memory context: %w", name, shmalloc.ErrNoMemory)
	}
	build := sdk.ForEntity(entity).InitChild(context, name)
	target.MemoryContext.Set(context)

	const headerWords = unsafe.Sizeof(layout.AclGraphHeader{}) / unsafe.Sizeof(uint32(0))
	header := layout.AclGraphHeader{Classes: m.Classes}
	if m.fieldmark {
		header.Format = uint32(layout.AclGraphFieldmark)
	}
	header.Net6SourceWords = uint32(len(m.net6Source))
	header.SourceRankBits = m.SourceRankBits
	count := uint64(headerWords) + uint64(header.Net6SourceWords)
	for level, words := range m.Levels {
		header.Lengths[level] = uint32(len(words))
		count += uint64(len(words))
	}
	cells := graphWords(&target.Words)
	if err := build.BuildZeroedVSlice(cells, count); err != nil {
		FreeGraph(target)
		return err
	}

	// Copy the header in its native field order, even across extents.
	var parts [2 + levels][]uint32
	parts[0] = unsafe.Slice((*uint32)(unsafe.Pointer(&header)), headerWords)
	copy(parts[1:], m.Levels[:])
	parts[1+levels] = m.net6Source
	remaining := parts[:]
	for extent := range sdk.VSliceExtents(cells) {
		remaining = copyGraphWords(extent, remaining)
	}
	return nil
}

// copyGraphWords fills one extent and returns the unwritten suffix.
// A page can cross an extent boundary.
func copyGraphWords(extent []uint32, parts [][]uint32) [][]uint32 {
	for len(extent) > 0 && len(parts) > 0 {
		copied := copy(extent, parts[0])
		extent = extent[copied:]
		parts[0] = parts[0][copied:]
		if len(parts[0]) == 0 {
			parts = parts[1:]
		}
	}
	return parts
}

// graphWords interprets the shared descriptor as a vector of graph words.
func graphWords(target *layout.ShmVmapDesc) *shm.VSlice[uint32] {
	return (*shm.VSlice[uint32])(unsafe.Pointer(target))
}

// FreeGraph releases the graph and its memory context. A zero graph is safe.
func FreeGraph(graph *layout.AclGraphConfig) {
	context := graph.MemoryContext.Get()
	if context == nil {
		return
	}
	sdk.FreeVSlice(context, graphWords(&graph.Words))
	parent := context.Parent.Get()
	shmalloc.ContextFini(context)
	shmalloc.FreeNode(parent, context, 0)
	graph.MemoryContext.Set(nil)
}
