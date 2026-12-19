//go:build sdk_rust_fixtures

package dataplane_test

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
)

// shelfFrame returns a frame whose first two bytes name the cell and whose
// last bytes hold the value, as peek compares them.
func shelfFrame(cell int, value sdkfixture.Cell) []byte {
	frame := cellFrame(cell)
	for _, word := range value.Words {
		frame = binary.LittleEndian.AppendUint64(frame, word)
	}
	return frame
}

// Test_Peek_Shelf_EveryWorkerReadsEachCell verifies that a module linking a
// shelf object, whose cells span two extents, reads each cell on every
// worker through the view the object prepares, and drops a packet that
// holds another cell's value.
func Test_Peek_Shelf_EveryWorkerReadsEachCell(t *testing.T) {
	table := replicaTable(replicaCells)
	bed := newReplicaBed(t)
	shelf, err := sdkfixture.NewShelfObject(bed.agent, "shelf", table)
	require.NoError(t, err)
	bed.freeAtEnd(shelf)
	require.EqualValues(t, 2, shelf.Body().Cells.ExtentCount)
	require.NoError(t, cpconfig.UpdateObjects(bed.instance, []*layout.CpObject{shelf.Header()}, bed.deliver()))
	peek, err := sdkfixture.NewPeekConfig(bed.agent, "peek", "shelf")
	require.NoError(t, err)
	bed.freeAtEnd(peek)
	bed.serveBeforeForward(&instance{moduleType: "peek", name: "peek", config: peek})
	frames := make([][]byte, 0, replicaCells)
	for cell := range replicaCells {
		frames = append(frames, shelfFrame(cell, table[cell]))
	}
	other := shelfFrame(0, table[1])

	for worker := range replicaWorkers {
		result := bed.run(worker, append(frames, other)...)

		require.ElementsMatch(t, frames, result.Output, "worker %d", worker)
		require.Equal(t, [][]byte{other}, result.Drop, "worker %d", worker)
	}
}
