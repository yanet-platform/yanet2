//go:build linux && (amd64 || arm64)

package lpm

import (
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Free returns the pages of a tree and unlinks the tree's memory context,
// which leaves the tree zeroed.
//
// It is safe on a zeroed tree. A tree is freed before the entity that owns
// it is finalised.
func Free(tree *layout.Lpm) {
	sdk.FreeVSlice(&tree.MemoryContext, pageSlice(tree))
	shmalloc.ContextFini(&tree.MemoryContext)
}
