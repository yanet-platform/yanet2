//go:build linux && (amd64 || arm64)

package classify

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// initNet6Array allocates the words of an index or join table in a child
// context. The caller frees the attribute on any failure.
func initNet6Array(array *layout.ClassifyNet6Array, entity *layout.CpEntity, name string, words uint64) (cellCursor, error) {
	context := shmalloc.AllocNode[layout.MemoryContext](&entity.MemoryContext, 0)
	if context == nil {
		return cellCursor{}, fmt.Errorf("IPv6 array %q: memory context: %w", name, shmalloc.ErrNoMemory)
	}
	build := sdk.ForEntity(entity).InitChild(context, name)
	array.MemoryContext.Set(context)
	cells := cellSlice(&array.Words)
	if err := build.BuildZeroedVSlice(cells, words); err != nil {
		return cellCursor{}, fmt.Errorf("IPv6 array %q of %d words: %w", name, words, err)
	}
	return newCellCursor(cells), nil
}

// FreeNet6 releases what a compile wrote into an IPv6 network attribute
// and zeroes it. It is safe on a zeroed attribute.
func FreeNet6(attr *layout.ClassifyAttrNet6) {
	freeTable(&attr.Hi.MemoryContext, cellSlice(&attr.Hi.Words))
	freeTable(&attr.Lo.MemoryContext, cellSlice(&attr.Lo.Words))
	freeTable(&attr.Comb.MemoryContext, cellSlice(&attr.Comb.Words))
	*attr = layout.ClassifyAttrNet6{}
}
