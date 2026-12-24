//go:build linux && (amd64 || arm64)

package aclshm

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm/internal/decision"
)

// storeGraph writes one virtual slice per family. Class counts and level lengths
// precede the pages, all measured in 32-bit words.
func storeGraph(
	entity *layout.CpEntity,
	target *layout.AclGraphConfig,
	name string,
	classes decision.Classes,
	graph decision.Graph,
) error {
	context := shmalloc.AllocNode[layout.MemoryContext](&entity.MemoryContext, 0)
	if context == nil {
		return fmt.Errorf("graph %q: memory context: %w", name, shmalloc.ErrNoMemory)
	}
	build := sdk.ForEntity(entity).InitChild(context, name)
	target.MemoryContext.Set(context)

	const headerWords = unsafe.Sizeof(layout.AclGraphHeader{}) / unsafe.Sizeof(uint32(0))
	header := layout.AclGraphHeader{Classes: classes}
	count := uint64(headerWords)
	for level, words := range graph {
		header.Lengths[level] = uint32(len(words))
		count += uint64(len(words))
	}
	cells := graphWords(&target.Words)
	if err := build.BuildZeroedVSlice(cells, count); err != nil {
		return err
	}

	// Copy the header in its native field order, even across extents.
	var parts [1 + len(graph)][]uint32
	parts[0] = unsafe.Slice((*uint32)(unsafe.Pointer(&header)), headerWords)
	copy(parts[1:], graph[:])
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
