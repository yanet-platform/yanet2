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
	sdk.FreeVSlice(&tree.MemoryContext, pageSlice(&tree.Pages))
	shmalloc.ContextFini(&tree.MemoryContext)
}

// FreeClasses releases the pages and their separately allocated context.
//
// An empty or already released tree owns no context.
func FreeClasses(tree *layout.LpmClassTree) {
	context := tree.MemoryContext.Get()
	if context == nil {
		return
	}
	sdk.FreeVSlice(context, pageSlice(&tree.Pages))
	parent := context.Parent.Get()
	shmalloc.ContextFini(context)
	shmalloc.FreeNode(parent, context, 0)
	tree.MemoryContext.Set(nil)
}
