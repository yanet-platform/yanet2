//go:build sdk_rust_fixtures

package dataplane_test

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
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

// servePeek publishes a shelf object of the table and a peek configuration
// linking it before a forwarding instance, and returns the object.
func (m *bed) servePeek(table []sdkfixture.Cell) *sdkfixture.ShelfHandle {
	m.t.Helper()

	shelf, err := sdkfixture.NewShelfObject(m.agent, "shelf", table)
	require.NoError(m.t, err)
	m.freeAtEnd(shelf)
	require.NoError(m.t, cpconfig.UpdateObjects(m.instance, []*layout.CpObject{shelf.Header()}, m.deliver()))
	peek, err := sdkfixture.NewPeekConfig(m.agent, "peek", "shelf")
	require.NoError(m.t, err)
	m.freeAtEnd(peek)
	m.serveBeforeForward(&instance{moduleType: "peek", name: "peek", config: peek})
	return shelf
}

// Test_Peek_Shelf_EveryWorkerReadsEachCell verifies that a module linking a
// shelf object, whose cells span two extents, reads each cell on every
// worker through the view the object prepares, and drops a packet that
// holds another cell's value.
func Test_Peek_Shelf_EveryWorkerReadsEachCell(t *testing.T) {
	table := replicaTable(replicaCells)
	bed := newReplicaBed(t)
	shelf := bed.servePeek(table)
	require.Len(t, shelf.Body().Cells.ExtentTable(), 2)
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

// Test_Peek_Shelf_WorkersAddToTheSameSums verifies that the atomics of a
// shelf object, which span two extents, are one memory for every worker and
// for the control plane, which reads there what all of them added.
func Test_Peek_Shelf_WorkersAddToTheSameSums(t *testing.T) {
	table := replicaTable(replicaCells)
	bed := newReplicaBed(t)
	shelf := bed.servePeek(table)
	require.Len(t, shelf.Body().Sums.ExtentTable(), 2)
	frames := make([][]byte, 0, replicaCells)
	want := make([]sdkfixture.Sums, replicaCells)
	for cell := range replicaCells {
		frames = append(frames, shelfFrame(cell, table[cell]))
		for word, value := range table[cell].Words {
			want[cell].Words[word].Store(replicaWorkers * value)
		}
	}

	for worker := range replicaWorkers {
		require.ElementsMatch(t, frames, bed.run(worker, frames...).Output, "worker %d", worker)
	}

	view, err := sdk.MapVSlice(bed.instance, &shelf.Body().Sums)
	require.NoError(t, err)
	defer func() { require.NoError(t, view.Close()) }()
	require.Equal(t, want, view.Slice())
}
