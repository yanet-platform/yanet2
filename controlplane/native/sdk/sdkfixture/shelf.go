//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
)

// NewShelfObject builds a shelf object named name in the agent's memory,
// which holds the cells, filled through a mapping of their own, and a zeroed
// sum of each.
//
// Cells that a page-aligned split serves with fewer pages than one block
// span several extents, which the dataplane maps into one range, and so do
// their sums, which are of the same size. A name its field cannot hold is
// refused before anything is allocated. A failure frees what the build took.
func NewShelfObject(owner *agent.Agent, name string, cells []Cell) (*ShelfHandle, error) {
	if err := cpconfig.CheckObjectName(name); err != nil {
		return nil, err
	}
	return sdk.BuildObject(owner, name, func(object *ShelfObject) error {
		build := sdk.ForEntity(&object.Header.Entity)
		if err := build.BuildZeroedVSlice(&object.Body.Sums, uint64(len(cells))); err != nil {
			return fmt.Errorf("sums: %w", err)
		}
		field := &object.Body.Cells
		if err := build.BuildZeroedVSlice(field, uint64(len(cells))); err != nil {
			return fmt.Errorf("cells: %w", err)
		}
		view, err := sdk.MapVSlice(owner.Instance, field)
		if err != nil {
			return fmt.Errorf("cells: %w", err)
		}
		copy(view.Slice(), cells)
		return view.Close()
	})
}

// NewPeekConfig builds a peek configuration named name in the agent's
// memory, which links the shelf object named shelf. A generation must hold
// the shelf when the configuration is published.
func NewPeekConfig(owner *agent.Agent, name, shelf string) (*PeekHandle, error) {
	if err := cpconfig.CheckObjectName(shelf); err != nil {
		return nil, err
	}
	return sdk.BuildModule(owner, name, func(config *PeekModule) error {
		return config.LinkShelf(shelf)
	})
}
