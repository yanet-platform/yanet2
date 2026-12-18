//go:build sdk_rust_fixtures

package dataplane_test

import (
	"encoding/binary"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// replicaCells is the cells of a replica configuration: 22800 bytes, which
// split into extents of 16384 and 8192 bytes.
const replicaCells = 150

// replicaWorkers is the workers of a replica bed.
const replicaWorkers = 2

// newReplica starts a bed of two workers that publishes a replica
// configuration of the table before a forwarding instance.
func newReplica(t *testing.T, table []sdkfixture.Cell) (*bed, *sdkfixture.ReplicaHandle) {
	t.Helper()
	bed := newBed(t, func(config *nativetest.Config) { config.Workers = replicaWorkers })
	config, err := sdkfixture.NewReplicaConfig(bed.agent, "replica", table)
	require.NoError(t, err)
	bed.freeAtEnd(config)
	bed.serveBeforeForward(&instance{moduleType: "replica", name: "replica", config: config})
	return bed, config
}

// replicaTable returns count cells, each word naming its cell and itself.
func replicaTable(count int) []sdkfixture.Cell {
	table := make([]sdkfixture.Cell, count)
	for idx := range table {
		for word := range table[idx].Words {
			table[idx].Words[word] = uint64(idx)<<32 | uint64(word+1)
		}
	}
	return table
}

// cellFrame returns a frame whose first two bytes name the cell.
func cellFrame(cell int) []byte {
	frame := arpFrames(1)[0]
	binary.BigEndian.PutUint16(frame, uint16(cell))
	return frame
}

// workerCells returns a copy of the worker's cells, read through a mapping.
func workerCells(t *testing.T, bed *bed, config *sdkfixture.ReplicaHandle, worker uint64) []sdkfixture.Cell {
	t.Helper()
	view, err := sdk.MapVSlice(bed.instance, &config.Body().Cells.Slot(worker).Cells)
	require.NoError(t, err)
	defer func() { require.NoError(t, view.Close()) }()
	return append([]sdkfixture.Cell(nil), view.Slice()...)
}

// firstExtentBytes returns the bytes of a run's first extent.
func firstExtentBytes(run *shm.VSlice[sdkfixture.Cell]) uint64 {
	return unsafe.Slice(run.Extents.Get(), run.ExtentCount)[0].Bytes
}

// Test_Replica_WorkerCells_HoldEachWorkersWritesAlone verifies that a
// worker's writes to the cells around the boundary of the two extents of
// its run, the cell across it included, land in its own run alone.
func Test_Replica_WorkerCells_HoldEachWorkersWritesAlone(t *testing.T) {
	table := replicaTable(replicaCells)
	bed, config := newReplica(t, table)
	run := &config.Body().Cells.Slot(0).Cells
	require.EqualValues(t, 2, run.ExtentCount)
	across := int(firstExtentBytes(run) / uint64(unsafe.Sizeof(sdkfixture.Cell{})))
	written := [replicaWorkers][]int{{across - 1, across, across + 1}, {0, across, replicaCells - 1}}

	for worker, cells := range written {
		frames := make([][]byte, 0, len(cells))
		for _, cell := range cells {
			frames = append(frames, cellFrame(cell))
		}
		require.ElementsMatch(t, frames, bed.run(worker, frames...).Output)
	}

	for worker, cells := range written {
		require.EqualValues(t, 2, config.Body().Cells.Slot(uint64(worker)).Cells.ExtentCount)
		want := make([]sdkfixture.Cell, replicaCells)
		for _, cell := range cells {
			want[cell] = table[cell]
		}
		require.Equal(t, want, workerCells(t, bed, config, uint64(worker)), "worker %d", worker)
	}
}

// Test_Replica_Table_EveryWorkerReadsEveryCell verifies that every worker
// reads each cell of a table of two extents, and that a packet naming no
// cell drops.
func Test_Replica_Table_EveryWorkerReadsEveryCell(t *testing.T) {
	table := replicaTable(replicaCells)
	bed, config := newReplica(t, table)
	require.EqualValues(t, 2, config.Body().Table.ExtentCount)
	frames := make([][]byte, 0, replicaCells)
	for cell := range replicaCells {
		frames = append(frames, cellFrame(cell))
	}
	missing := cellFrame(replicaCells)

	for worker := range replicaWorkers {
		result := bed.run(worker, append(frames, missing)...)

		require.ElementsMatch(t, frames, result.Output, "worker %d", worker)
		require.Equal(t, [][]byte{missing}, result.Drop, "worker %d", worker)
		require.Equal(t, table, workerCells(t, bed, config, uint64(worker)), "worker %d", worker)
	}
}
