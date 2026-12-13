//go:build sdk_rust_fixtures

package dataplane_test

import (
	"fmt"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
)

// sweptStates is the number of state objects a swept bed links: three
// claims each, the prepared value, the worker's slot and its region, past
// the 512 the commit's check keeps at once, so it takes two passes.
const sweptStates = 200

// sweepInstance builds a sweep configuration named name linking the state
// objects named states, as an instance of the module type sweep.
func (m *bed) sweepInstance(name string, states []string) *instance {
	m.t.Helper()

	config, err := sdkfixture.NewSweepConfig(m.agent, name, states)
	require.NoError(m.t, err)
	m.freeAtEnd(config)
	return &instance{moduleType: "sweep", name: name, config: config}
}

// servedSweep publishes sweptStates state objects, state n from seed
// 1000 * (n + 1), and serves a sweep linking them all, in order, before a
// forwarding instance.
//
// The control plane's zone holds a counter storage per object and worker.
func servedSweep(t *testing.T) (*bed, *instance) {
	t.Helper()

	bed := newBed(t, func(config *nativetest.Config) {
		config.CPMemory = uint64(64 * datasize.MB)
	})
	names := make([]string, 0, sweptStates)
	objects := make([]*stateObject, 0, sweptStates)
	for idx := range sweptStates {
		name := fmt.Sprintf("state %d", idx)
		names = append(names, name)
		objects = append(objects, bed.state(name, 1000*uint64(idx+1)))
	}
	bed.publishObjects(objects...)
	sweep := bed.sweepInstance("sweep", names)
	bed.serveBeforeForward(sweep)
	return bed, sweep
}

// Test_Sweep_Free_ReleasesLinksOnly verifies that retirement returns the
// link array without reclaiming the state objects it points to.
func Test_Sweep_Free_ReleasesLinksOnly(t *testing.T) {
	bed := newBed(t)
	left, right := bed.state("left", 11), bed.state("right", 22)
	bed.publishObjects(left, right)
	free := bed.agent.FreeSize()
	sweep := bed.sweepInstance("sweep", []string{"left", "right"})
	bed.publishModules(sweep)

	retire(t, bed, sweep)
	require.NoError(t, sweep.config.Free())

	require.Equal(t, free, bed.agent.FreeSize())
	require.Equal(t, uint64(11), sdkfixture.StateSeed(left.entity))
	require.Equal(t, uint64(22), sdkfixture.StateSeed(right.entity))
}

// Test_Sweep_Run_CountsInThePickedObject verifies that the module counts each
// packet in the worker's slot of the object its first byte selects: on
// worker 1, the slots of objects 0, 1 and 2 go from their seeds to 1001,
// 2001 and 3001.
func Test_Sweep_Run_CountsInThePickedObject(t *testing.T) {
	bed, sweep := servedSweep(t)

	bed.run(1, arpFrames(3)...)

	require.Equal(t, perWorkerValues(map[int]uint64{1: 1001 + 2001 + 3001}), bed.counter(sweep, "picked"))
}

// Test_Sweep_Run_SweepsEveryObject verifies that the module opens every
// linked object for each packet: on worker 1, each of three packets adds
// one to every object's region of the worker, so the swept counter sums
// one, two and three past the seeds over all the objects.
func Test_Sweep_Run_SweepsEveryObject(t *testing.T) {
	bed, sweep := servedSweep(t)

	bed.run(1, arpFrames(3)...)

	require.Equal(t, perWorkerValues(map[int]uint64{1: (1 + 2 + 3) * sweptStates}), bed.counter(sweep, "swept"))
}

// Test_Sweep_Run_PassesEveryPacket verifies that the module passes the
// packets on to the forwarding instance after it.
func Test_Sweep_Run_PassesEveryPacket(t *testing.T) {
	bed, _ := servedSweep(t)
	frames := arpFrames(3)

	result := bed.run(0, frames...)

	require.Equal(t, []fate{fateOutput, fateOutput, fateOutput}, fatesOf(result, frames))
}

// Test_Sweep_Run_NoStates_PassesEveryPacket verifies that a sweep linking no
// object commits and passes the packets on.
func Test_Sweep_Run_NoStates_PassesEveryPacket(t *testing.T) {
	bed := newBed(t)
	bed.serveBeforeForward(bed.sweepInstance("sweep", nil))
	frames := arpFrames(2)

	result := bed.run(1, frames...)

	require.Equal(t, []fate{fateOutput, fateOutput}, fatesOf(result, frames))
}
