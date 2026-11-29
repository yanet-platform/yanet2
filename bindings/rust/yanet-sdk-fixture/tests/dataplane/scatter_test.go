//go:build sdk_rust_fixtures

package dataplane_test

import (
	"math"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// buildScatter builds a scatter configuration named scatter over the agent,
// without registering it for cleanup.
func buildScatter(owner *agent.Agent, count, stride uint64) (*moduleConfig, error) {
	module, err := sdkfixture.NewScatterConfig(owner, "scatter", count, stride)
	return moduleHandle(module, err, sdkfixture.FreeScatterConfig)
}

// servedScatter publishes a scatter configuration the agent built before a
// forwarding instance and returns its instance.
func servedScatter(t *testing.T, bed *bed, owner *agent.Agent, count, stride uint64) *instance {
	t.Helper()

	config, err := buildScatter(owner, count, stride)
	require.NoError(t, err)
	bed.freeAtEnd(config)
	inst := &instance{moduleType: "scatter", name: "scatter", config: config}
	bed.serveBeforeForward(inst)
	return inst
}

// Test_Scatter_Workers_CountInTheirOwnArrays verifies that each worker
// counts in its own array, finding there what its earlier rounds left and
// nothing another worker counted.
func Test_Scatter_Workers_CountInTheirOwnArrays(t *testing.T) {
	bed := newBed(t)
	inst := servedScatter(t, bed, bed.agent, 4, 1)

	bed.run(0, arpFrames(3)...)
	bed.run(0, arpFrames(1)...)
	bed.run(1, arpFrames(1)...)

	// Worker 0 counts 1, 1, 1, then 2 at index 0; worker 1 counts 1 there.
	require.Equal(t, perWorkerValues(map[int]uint64{0: 5, 1: 1}), bed.counter(inst, "counted"))
	require.Equal(t, perWorkerValues(map[int]uint64{}), bed.counter(inst, "missed"))
}

// Test_Scatter_IndexPastTheArray_IsMissed verifies that a packet whose index
// is past the array reaches no value and is counted as missed.
func Test_Scatter_IndexPastTheArray_IsMissed(t *testing.T) {
	bed := newBed(t)
	inst := servedScatter(t, bed, bed.agent, 2, 1)

	bed.run(0, arpFrames(4)...)

	require.Equal(t, perWorkerValues(map[int]uint64{0: 2}), bed.counter(inst, "counted"))
	require.Equal(t, perWorkerValues(map[int]uint64{0: 2}), bed.counter(inst, "missed"))
}

// largeScatterBed starts a bed of one worker with an agent whose memory
// holds a big array past the largest block, and returns both.
func largeScatterBed(t *testing.T) (*bed, *agent.Agent) {
	t.Helper()

	bed := newBed(t, withWorkers(1), func(config *dataplaneut.Config) {
		config.CPMemory = uint64(512 * datasize.MB)
	})
	return bed, attach(t, bed.instance, "large", 256*datasize.MB)
}

// Test_Scatter_Values_SpanBlocks verifies that an array past the largest
// block is split into chunks the handler reaches on either side of their
// boundary, each value where the build's chunk table places it.
//
// The array is built for one value past a chunk, so it takes two whole
// chunks, and the stride sends the second packet's index to the first value
// of the second chunk and the third's past the array.
func Test_Scatter_Values_SpanBlocks(t *testing.T) {
	bed, owner := largeScatterBed(t)
	chunk := sdkfixture.ScatterChunkLen()
	inst := servedScatter(t, bed, owner, chunk+1, chunk)

	bed.run(0, arpFrames(3)...)
	bed.run(0, arpFrames(2)...)

	// Index 0 counts 1, then 2; index chunk counts 1, then 2.
	require.Equal(t, [][]uint64{{6}}, bed.counter(inst, "counted"))
	require.Equal(t, [][]uint64{{1}}, bed.counter(inst, "missed"))
	values := map[uint64]uint64{}
	for _, idx := range []uint64{0, 1, chunk - 1, chunk, chunk + 1, 2*chunk - 1} {
		value, ok := sdkfixture.ScatterValue(inst.config.entity, 0, idx)
		require.True(t, ok, "index %d", idx)
		values[idx] = value
	}
	require.Equal(t, map[uint64]uint64{0: 2, 1: 0, chunk - 1: 0, chunk: 2, chunk + 1: 0, 2*chunk - 1: 0}, values)
	_, ok := sdkfixture.ScatterValue(inst.config.entity, 0, 2*chunk)
	require.False(t, ok)
}

// Test_Scatter_Free_ArrayPastTheLargestBlock_ReturnsMemoryToBaseline
// verifies that an array past the largest block takes more than one block,
// and that freeing it gives back all it took.
func Test_Scatter_Free_ArrayPastTheLargestBlock_ReturnsMemoryToBaseline(t *testing.T) {
	_, owner := largeScatterBed(t)
	baseline := freeSize(owner)

	config, err := buildScatter(owner, sdkfixture.ScatterChunkLen()+1, 1)
	require.NoError(t, err)
	require.Greater(t, baseline-freeSize(owner), uint64(shmalloc.MaxSize))
	require.NoError(t, config.Free())

	require.Equal(t, baseline, freeSize(owner))
}

// Test_Scatter_Build_TablePastTheLargestBlock_IsRefused verifies that a
// count whose chunk table the largest block cannot hold is refused as an
// invalid argument and gives back all the build took.
func Test_Scatter_Build_TablePastTheLargestBlock_IsRefused(t *testing.T) {
	bed := newBed(t)

	_, err := buildScatter(bed.agent, math.MaxUint64, 1)

	require.ErrorIs(t, err, sdkfixture.ErrInvalidArgument)
	require.Zero(t, bed.used())
}

// Test_Scatter_Build_EachAllocationRefused_ReturnsMemoryToBaseline verifies
// that a build refused at any of its allocations, its table and chunks
// included, refuses as exhausted and gives back all it took.
func Test_Scatter_Build_EachAllocationRefused_ReturnsMemoryToBaseline(t *testing.T) {
	bed := newBed(t)

	sweepAllocations(t, bed.agent, func(owner *agent.Agent) (func() error, error) {
		config, err := buildScatter(owner, 300, 1)
		if err != nil {
			return nil, err
		}
		return config.Free, nil
	})
}
