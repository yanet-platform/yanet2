//go:build linux && (amd64 || arm64)

package statemap_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
)

// insertLayers inserts that many two-worker layers into the memory's
// table and returns them oldest first.
func insertLayers(t *testing.T, memory *layerMemory, count int) []*layout.Fwmap {
	t.Helper()
	layers := make([]*layout.Fwmap, 0, count)
	for range count {
		require.NoError(t, statemap.InsertLayer(&memory.Table, &memory.Context, fw4Config(16, 4, 2)))
		layers = append(layers, memory.Table.Head.Get())
	}
	return layers
}

// chain returns the layers from the first on.
func chain(layer *layout.Fwmap) []*layout.Fwmap {
	var layers []*layout.Fwmap
	for ; layer != nil; layer = layer.Next.Get() {
		layers = append(layers, layer)
	}
	return layers
}

// setDeadline stands for the workers of a layer that wrote entries
// expiring by the deadline, the second worker the later one.
func setDeadline(layer *layout.Fwmap, deadline uint64) {
	counters := layer.Counters(int(layer.WorkerCount))
	counters[0].MaxDeadline = deadline / 2
	counters[1].MaxDeadline = deadline
}

// freeTable frees every layer of the memory's table.
func freeTable(memory *layerMemory) {
	statemap.FreeStale(&memory.Table, &memory.Context)
	for _, layer := range chain(memory.Table.Head.Get()) {
		statemap.FreeLayer(&memory.Context, layer)
	}
	memory.Table.Head.Set(nil)
}

// Test_InsertLayer_PrependsHead verifies that a layer inserted into an
// empty table becomes its only layer, and one inserted later becomes the
// head with the earlier layers behind it.
func Test_InsertLayer_PrependsHead(t *testing.T) {
	memory := newLayerMemory(t, datasize.MB)

	layers := insertLayers(t, memory, 3)

	require.Equal(t, []*layout.Fwmap{layers[2], layers[1], layers[0]}, chain(memory.Table.Head.Get()))
	require.Equal(t, uint32(3), statemap.LayerCount(memory.Table.Head.Get()))
	freeTable(memory)
	require.Zero(t, memory.used())
}

// Test_InsertLayer_FailedBuildLeavesChain verifies that a refused or
// exhausted layer build leaves the table's chain as it was and gives
// every byte back.
func Test_InsertLayer_FailedBuildLeavesChain(t *testing.T) {
	memory := newLayerMemory(t, datasize.MB)
	layers := insertLayers(t, memory, 2)
	used := memory.used()

	err := statemap.InsertLayer(&memory.Table, &memory.Context, fw4Config(16, 0, 0))
	require.ErrorIs(t, err, statemap.ErrInvalidConfig)

	restore := nativetest.LeaveOnly(t, &memory.Allocator)
	err = statemap.InsertLayer(&memory.Table, &memory.Context, fw4Config(16, 0, 1))
	restore()
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)

	require.Equal(t, []*layout.Fwmap{layers[1], layers[0]}, chain(memory.Table.Head.Get()))
	require.Equal(t, used, memory.used())
	freeTable(memory)
}

// Test_UnlinkStale_MovesExpiredTail verifies that only an expired oldest
// layer behind the head moves to the stale chain, newest stale layer
// first, and that freeing the stale chain returns their memory.
func Test_UnlinkStale_MovesExpiredTail(t *testing.T) {
	memory := newLayerMemory(t, datasize.MB)
	layers := insertLayers(t, memory, 3)
	setDeadline(layers[0], 10)
	setDeadline(layers[1], 20)
	setDeadline(layers[2], 5)
	table := &memory.Table

	statemap.UnlinkStale(table, 15)
	require.Equal(t, []*layout.Fwmap{layers[2], layers[1]}, chain(table.Head.Get()))
	require.Equal(t, []*layout.Fwmap{layers[0]}, chain(table.Stale.Get()))

	statemap.UnlinkStale(table, 15)
	require.Equal(t, []*layout.Fwmap{layers[2], layers[1]}, chain(table.Head.Get()), "the tail is live")

	statemap.UnlinkStale(table, 20)
	require.Equal(t, []*layout.Fwmap{layers[2]}, chain(table.Head.Get()))
	require.Equal(t, []*layout.Fwmap{layers[1], layers[0]}, chain(table.Stale.Get()))
	require.Equal(t, uint32(2), statemap.StaleCount(table))

	statemap.UnlinkStale(table, 100)
	require.Equal(t, []*layout.Fwmap{layers[2]}, chain(table.Head.Get()), "the head is never unlinked")

	statemap.FreeStale(table, &memory.Context)
	require.True(t, table.Stale.IsNil())
	require.Zero(t, statemap.StaleCount(table))
	freeTable(memory)
	require.Zero(t, memory.used())
}

// Test_HasReclaimable_ReportsRoundWork verifies that a table has work for
// a reclamation round while a layer awaits its release or its oldest
// layer behind the head has expired, and none otherwise.
func Test_HasReclaimable_ReportsRoundWork(t *testing.T) {
	cases := []struct {
		name   string
		layers int
		unlink bool
		now    uint64
		want   bool
	}{
		{name: "empty table", now: 100},
		{name: "expired head alone", layers: 1, now: 100},
		{name: "live tail", layers: 2, now: 5},
		{name: "expired tail", layers: 2, now: 10, want: true},
		{name: "layer awaiting release", layers: 2, unlink: true, now: 5, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newLayerMemory(t, datasize.MB)
			for _, layer := range insertLayers(t, memory, tc.layers) {
				setDeadline(layer, 10)
			}
			if tc.unlink {
				statemap.UnlinkStale(&memory.Table, 10)
			}

			require.Equal(t, tc.want, statemap.HasReclaimable(&memory.Table, tc.now))
			freeTable(memory)
		})
	}
}

// Test_LayerStats_ReportsCountersAndMemory verifies that a layer's stats
// sum its workers' elements, take the longest chain and latest deadline
// of any worker, count the layers from it on and measure the memory the
// layer holds.
func Test_LayerStats_ReportsCountersAndMemory(t *testing.T) {
	memory := newLayerMemory(t, datasize.MB)
	layers := insertLayers(t, memory, 2)
	head := layers[1]
	used := memory.used() / 2

	empty := statemap.LayerStats(head)
	require.Equal(t, statemap.Stats{IndexSize: 16, ExtraBucketCount: 4, LayerCount: 2, MemoryUsed: used}, empty)

	counters := head.Counters(2)
	counters[0] = layout.FwmapCounter{MaxChain: 2, TotalElements: 3, MaxDeadline: 9}
	counters[1] = layout.FwmapCounter{MaxChain: 7, TotalElements: 4, MaxDeadline: 5}
	filled := statemap.LayerStats(head)
	require.Equal(t, statemap.Stats{
		IndexSize: 16, ExtraBucketCount: 4, MaxChainLength: 7, LayerCount: 2,
		TotalElements: 7, MaxDeadline: 9, MemoryUsed: used,
	}, filled)
	freeTable(memory)
}
