//go:build linux && (amd64 || arm64)

package lpm

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Free returns the pages of a tree, unlinks a slice of several extents
// from the entity that owns the tree and unlinks the tree's memory
// context, which leaves the tree zeroed.
//
// It is safe on a zeroed tree. A slice of several extents must be freed
// with the entity that links it, or Free panics with the refusal, as a
// misuse of the allocator does.
func Free(tree *layout.Lpm, entity *layout.CpEntity) {
	if err := sdk.FreeVSlice(&tree.MemoryContext, entity, pageSlice(tree)); err != nil {
		panic(fmt.Errorf("lpm: free a tree: %w", err))
	}
	shmalloc.ContextFini(&tree.MemoryContext)
}
