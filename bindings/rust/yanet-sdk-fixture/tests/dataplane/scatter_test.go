//go:build sdk_rust_fixtures

package dataplane_test

import (
	"math"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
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

// arrayObject is an array object a native builder made.
type arrayObject = handle[layout.CpObject]

// buildArray builds an array object named array of at least count values
// per worker over the agent, without registering it for cleanup.
func buildArray(owner *agent.Agent, count uint64) (*arrayObject, error) {
	object, err := sdkfixture.NewArrayObject(owner, "array", count)
	if err != nil {
		return nil, err
	}
	return &arrayObject{entity: object, free: sdkfixture.FreeArrayObject}, nil
}

// publishedArray builds an array object named array over the agent, which
// must succeed, frees it when the test ends, and publishes it.
func (m *bed) publishedArray(owner *agent.Agent, count uint64) *arrayObject {
	m.t.Helper()

	object, err := buildArray(owner, count)
	require.NoError(m.t, err)
	m.t.Cleanup(func() { _ = object.Free() })
	m.publishObjects(object)
	return object
}

// linkedScatterInstance builds a linked scatter configuration named linked
// linking the array object named array, as an instance of its module type.
func (m *bed) linkedScatterInstance(stride uint64) *instance {
	m.t.Helper()

	module, err := sdkfixture.NewLinkedScatterConfig(m.agent, "linked", "array", stride)
	config, err := moduleHandle(module, err, sdkfixture.FreeLinkedScatterConfig)
	require.NoError(m.t, err)
	m.freeAtEnd(config)
	return &instance{moduleType: "linked_scatter", name: "linked", config: config}
}

// arrayValues returns the values at the indices of the worker's array of the
// object.
func arrayValues(t *testing.T, object *arrayObject, worker uint64, indices ...uint64) []uint64 {
	t.Helper()

	values := make([]uint64, 0, len(indices))
	for _, idx := range indices {
		value, ok := sdkfixture.ArrayValue(object.entity, worker, idx)
		require.True(t, ok, "worker %d index %d", worker, idx)
		values = append(values, value)
	}
	return values
}

// Test_LinkedScatter_Run_CountsInTheObjectsArrays verifies that a module
// counts in the big array of the linked object's worker it runs on, and no
// other worker's array changes.
func Test_LinkedScatter_Run_CountsInTheObjectsArrays(t *testing.T) {
	bed := newBed(t)
	object := bed.publishedArray(bed.agent, 4)
	inst := bed.linkedScatterInstance(1)
	bed.serveBeforeForward(inst)

	bed.run(0, arpFrames(3)...)
	bed.run(1, arpFrames(1)...)

	require.Equal(t, perWorkerValues(map[int]uint64{0: 3, 1: 1}), bed.counter(inst, "counted"))
	require.Equal(t, []uint64{1, 1, 1, 0}, arrayValues(t, object, 0, 0, 1, 2, 3))
	require.Equal(t, []uint64{1, 0, 0, 0}, arrayValues(t, object, 1, 0, 1, 2, 3))
	require.Equal(t, []uint64{0, 0, 0, 0}, arrayValues(t, object, 2, 0, 1, 2, 3))
}

// Test_LinkedScatter_ConfigReplace_KeepsTheValues verifies that the linked
// object's values outlive the configuration linking it: after a replacement,
// a packet on worker 0 counts on from 1 to 2 at its index.
func Test_LinkedScatter_ConfigReplace_KeepsTheValues(t *testing.T) {
	bed := newBed(t)
	object := bed.publishedArray(bed.agent, 4)
	inst := bed.linkedScatterInstance(1)
	bed.serveBeforeForward(inst)
	bed.run(0, arpFrames(1)...)
	replacement := bed.linkedScatterInstance(1)
	replacement.path = inst.path
	bed.publishModules(replacement)
	before := bed.counter(replacement, "counted")

	bed.run(0, arpFrames(1)...)

	growth := counterGrowth(t, before, bed.counter(replacement, "counted"))
	require.Equal(t, perWorkerValues(map[int]uint64{0: 2}), growth)
	require.Equal(t, []uint64{2, 0}, arrayValues(t, object, 0, 0, 1))
}

// Test_ArrayObject_Values_SpanBlocks verifies that an object's array past the
// largest block is split into chunks a linked module reaches on either side
// of their boundary, each value where the object's chunk table places it.
//
// The array is built for one value past a chunk, and the stride sends the
// second packet's index to the first value of the second chunk and the
// third's past the array.
func Test_ArrayObject_Values_SpanBlocks(t *testing.T) {
	bed, owner := largeScatterBed(t)
	chunk := sdkfixture.ScatterChunkLen()
	object := bed.publishedArray(owner, chunk+1)
	inst := bed.linkedScatterInstance(chunk)
	bed.serveBeforeForward(inst)

	bed.run(0, arpFrames(3)...)

	require.Equal(t, [][]uint64{{2}}, bed.counter(inst, "counted"))
	require.Equal(t, [][]uint64{{1}}, bed.counter(inst, "missed"))
	require.Equal(t, []uint64{1, 0, 0, 1, 0, 0}, arrayValues(t, object, 0, 0, 1, chunk-1, chunk, chunk+1, 2*chunk-1))
}

// Test_ArrayObject_Free_ArrayPastTheLargestBlock_ReturnsMemoryToBaseline
// verifies that an object's array past the largest block takes more than one
// block, and that freeing the object gives back all it took.
func Test_ArrayObject_Free_ArrayPastTheLargestBlock_ReturnsMemoryToBaseline(t *testing.T) {
	_, owner := largeScatterBed(t)
	baseline := freeSize(owner)

	object, err := buildArray(owner, sdkfixture.ScatterChunkLen()+1)
	require.NoError(t, err)
	require.Greater(t, baseline-freeSize(owner), uint64(shmalloc.MaxSize))
	require.NoError(t, object.Free())

	require.Equal(t, baseline, freeSize(owner))
}

// Test_ArrayObject_Build_EachAllocationRefused_ReturnsMemoryToBaseline
// verifies that an object build refused at any of its allocations, its table
// and chunks included, refuses as exhausted and gives back all it took.
func Test_ArrayObject_Build_EachAllocationRefused_ReturnsMemoryToBaseline(t *testing.T) {
	bed := newBed(t)

	sweepAllocations(t, bed.agent, func(owner *agent.Agent) (func() error, error) {
		object, err := buildArray(owner, 300)
		if err != nil {
			return nil, err
		}
		return object.Free, nil
	})
}
