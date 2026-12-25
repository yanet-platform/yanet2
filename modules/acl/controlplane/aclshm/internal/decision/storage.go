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
	const headerWords = unsafe.Sizeof(layout.AclGraphHeader{}) / unsafe.Sizeof(uint32(0))
	header := layout.AclGraphHeader{Classes: m.Classes}
	for level, words := range m.Levels {
		header.Lengths[level] = uint32(len(words))
	}

	// Copy the header in its native field order, even across extents.
	var parts [1 + levels][]uint32
	parts[0] = unsafe.Slice((*uint32)(unsafe.Pointer(&header)), headerWords)
	copy(parts[1:], m.Levels[:])
	return commitWords(target, entity, name, parts[:])
}

// Commit writes the four lane tables in lookup order to one virtual slice.
func (m *Lanes) Commit(target *layout.AclGraphConfig, entity *layout.CpEntity, name string) error {
	destinations := ShareRuns(m.Destinations)
	answers := ShareRuns(m.Answers)
	target.Lanes = layout.AclLanesLayout{
		Devices:          uint32(len(m.Services)) / m.ServiceWidth,
		ServiceWidth:     m.ServiceWidth,
		DestinationRows:  uint32(len(m.Destinations)) / m.DestinationWidth,
		DestinationWidth: m.DestinationWidth,
		DestinationWords: uint32(len(destinations)),
		Sources:          uint32(len(m.Codes)) / m.CodeWords,
		CodeWords:        m.CodeWords,
		Answers:          uint32(len(m.Answers)),
		AnswerWords:      uint32(len(answers)),
	}
	return commitWords(target, entity, name, [][]uint32{
		m.Services, destinations, m.Codes, answers,
	})
}

func commitWords(target *layout.AclGraphConfig, entity *layout.CpEntity, name string, parts [][]uint32) error {
	context := shmalloc.AllocNode[layout.MemoryContext](&entity.MemoryContext, 0)
	if context == nil {
		return fmt.Errorf("graph %q: memory context: %w", name, shmalloc.ErrNoMemory)
	}
	build := sdk.ForEntity(entity).InitChild(context, name)
	target.MemoryContext.Set(context)

	var count uint64
	for _, words := range parts {
		count += uint64(len(words))
	}
	cells := graphWords(&target.Words)
	if err := build.BuildZeroedVSlice(cells, count); err != nil {
		FreeGraph(target)
		return err
	}
	remaining := parts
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
