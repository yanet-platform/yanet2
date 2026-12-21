//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
)

// NewReplicaConfig builds a replica configuration named name in the agent's
// memory: a run of zeroed cells per worker and the table, as many cells
// each as the table holds.
//
// A run that a page-aligned split serves with fewer pages than one block
// spans several extents, which the dataplane maps into one range. A
// failure frees what the build took. An exhausted agent fails with the
// allocator's out-of-memory error.
func NewReplicaConfig(owner *agent.Agent, name string, table []Cell) (*ReplicaHandle, error) {
	return sdk.BuildModule(owner, name, func(config *ReplicaModule) error {
		return buildReplica(owner, config, table)
	})
}

// buildReplica builds the body in its order: the workers' cells, then the
// table, which it fills through a mapping of its own.
func buildReplica(owner *agent.Agent, config *ReplicaModule, table []Cell) error {
	entity := &config.Header.Entity
	ctx := &entity.MemoryContext
	body := &config.Body
	count := uint64(len(table))
	err := sdk.BuildPerWorker(ctx, &body.Cells, owner.Instance.Dp.WorkerCount, func(worker uint64, record *CellsStorage) error {
		return sdk.BuildZeroedVSlice(ctx, entity, &record.Cells, count)
	})
	if err != nil {
		return workerFieldError("cells", err)
	}
	if err := sdk.BuildZeroedVSlice(ctx, entity, &body.Table, count); err != nil {
		return fmt.Errorf("table: %w", err)
	}
	view, err := sdk.MapVSlice(owner.Instance, &body.Table)
	if err != nil {
		return fmt.Errorf("table: %w", err)
	}
	copy(view.Slice(), table)
	return view.Close()
}
