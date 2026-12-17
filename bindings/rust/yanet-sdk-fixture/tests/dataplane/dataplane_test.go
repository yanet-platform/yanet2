//go:build sdk_rust_fixtures

package dataplane_test

import (
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
)

// Test_Fixture_Mode_FatesOfEachPacket verifies that a verdict puts a packet on
// exactly one list, and that a module which forgets a packet leaves it on
// none.
func Test_Fixture_Mode_FatesOfEachPacket(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  uint64
		count int
		want  []fate
	}{
		{
			name:  "forgotten packets are on no list",
			mode:  sdkfixture.FixtureModeForget,
			count: 3,
			want:  []fate{fateLost, fateLost, fateOutput},
		},
		{
			name:  "packets taken together are disposed of out of order",
			mode:  sdkfixture.FixtureModeShuffle,
			count: 3,
			want:  []fate{fateDrop, fateOutput, fateOutput},
		},
		{
			name:  "dispatch applies every verdict without a prepared value",
			mode:  sdkfixture.FixtureModeParity,
			count: 4,
			want:  []fate{fateOutput, fateDrop, fateOutput, fateDrop},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bed := newBed(t)
			frames := arpFrames(tc.count)

			result := bed.runFixture(tc.mode, frames...)

			require.Equal(t, tc.want, fatesOf(result, frames))
		})
	}
}

// Test_Fixture_PairedGateMiss verifies that only the forgotten first packet
// needs reclamation when the second worker never starts.
//
// Helper shutdown checks the packet zone balance, not just the mbuf pool.
func Test_Fixture_PairedGateMiss(t *testing.T) {
	bed := newBed(t)
	bed.serveBeforeForward(bed.fixtureInstance(fixtureOf(sdkfixture.FixtureModeForget)))

	_, err := bed.harness.PausedRoundPair(
		0, [2][]byte(arpFrames(2)), [2][]uint64{{1}}, 1,
		func() { t.Fatal("paused without reaching the gate") },
	)
	require.ErrorIs(t, err, syscall.EPROTO)
}

// Test_Fixture_ForgottenPackets_CountedByTheModuleCounters verifies that the
// counters of a module that forgets packets count every input, only the packet
// it passed on the way out, and no drop.
func Test_Fixture_ForgottenPackets_CountedByTheModuleCounters(t *testing.T) {
	bed := newBed(t)
	inst := bed.fixtureInstance(fixtureOf(sdkfixture.FixtureModeForget))
	bed.serveBeforeForward(inst)
	bed.run(0, arpFrames(3)...)

	for _, tc := range []struct {
		name    string
		counter string
		want    []uint64
	}{
		{name: "input counter counts every input", counter: "rx", want: packetsAndBytes(3, 180)},
		{name: "output counter counts only the passed packet", counter: "tx", want: packetsAndBytes(1, 60)},
		{name: "drop counter counts no forgotten packet", counter: "drop", want: packetsAndBytes(0, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, bed.counter(inst, tc.counter)[0])
		})
	}
}

// Test_Fixture_WorkerMode_ReadsTheRunningWorker verifies that a module reads
// the index of the worker its round runs on: worker 3 drops what workers
// before it pass.
func Test_Fixture_WorkerMode_ReadsTheRunningWorker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		worker int
		want   fate
	}{
		{name: "worker 2 passes", worker: 2, want: fateOutput},
		{name: "worker 3 drops", worker: 3, want: fateDrop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bed := newBed(t)
			require.NoError(t, bed.harness.SetTime(time.Unix(0, 0)))
			bed.serveBeforeForward(bed.fixtureInstance(fixtureOf(sdkfixture.FixtureModeWorker)))
			frames := arpFrames(1)

			result := bed.run(tc.worker, frames...)

			require.Equal(t, []fate{tc.want}, fatesOf(result, frames))
		})
	}
}

// Test_Fixture_WorkerMode_ReadsTheRoundTime verifies that a module reads the
// time of its round: the module drops once the time has passed 1000.
func Test_Fixture_WorkerMode_ReadsTheRoundTime(t *testing.T) {
	for _, tc := range []struct {
		name string
		now  time.Duration
		want fate
	}{
		{name: "time 1000 passes", now: 1000, want: fateOutput},
		{name: "time 1001 drops", now: 1001, want: fateDrop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bed := newBed(t)
			require.NoError(t, bed.harness.SetTime(time.Unix(0, int64(tc.now))))
			bed.serveBeforeForward(bed.fixtureInstance(fixtureOf(sdkfixture.FixtureModeWorker)))
			frames := arpFrames(1)

			result := bed.run(0, frames...)

			require.Equal(t, []fate{tc.want}, fatesOf(result, frames))
		})
	}
}

// Test_Tally_PreparedValue_DerivesFromItsConfiguration verifies that the value
// a module prepares at commit is derived from the configuration it was built
// with: twice the word must be 14 for the packet to pass.
func Test_Tally_PreparedValue_DerivesFromItsConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		word uint64
		want fate
	}{
		{name: "word of the configuration passes", word: 7, want: fateOutput},
		{name: "other word drops", word: 8, want: fateDrop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bed := newBed(t)
			bed.serveBeforeForward(bed.tallyInstance("config", tc.word))
			frames := arpFrames(1)

			result := bed.run(0, frames...)

			require.Equal(t, []fate{tc.want}, fatesOf(result, frames))
		})
	}
}

// Test_Tally_Counters_CountOnTheRunningWorker verifies that a counter added to
// by value, a counter added to through a handle, a pair of packets and bytes
// and two pairs, each picked by its index, are those registered under their
// names, with as many values, and that only the worker the round ran on counts.
func Test_Tally_Counters_CountOnTheRunningWorker(t *testing.T) {
	bed := newBed(t)
	inst := bed.tallyInstance("config", 7)
	bed.serveBeforeForward(inst)
	bed.run(1, arpFrames(5)...)

	for _, tc := range []struct {
		name    string
		counter string
		want    [][]uint64
	}{
		{name: "first counter by value", counter: "v0", want: [][]uint64{{0}, {2}, {0}, {0}}},
		{name: "second counter by value", counter: "v1", want: [][]uint64{{0}, {2}, {0}, {0}}},
		{name: "third counter by value", counter: "v2", want: [][]uint64{{0}, {1}, {0}, {0}}},
		{name: "counter by handle", counter: "held", want: [][]uint64{{0}, {10}, {0}, {0}}},
		{
			name:    "pair of packets and bytes",
			counter: "traffic",
			want:    [][]uint64{{0, 0}, packetsAndBytes(5, 300), {0, 0}, {0, 0}},
		},
		{
			name:    "pairs of an even and an odd first byte by index",
			counter: "parity",
			want: [][]uint64{
				{0, 0, 0, 0},
				append(packetsAndBytes(3, 180), packetsAndBytes(2, 120)...),
				{0, 0, 0, 0},
				{0, 0, 0, 0},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, bed.counter(inst, tc.counter))
		})
	}
}

// Test_Tally_TaggedCounters_CountInTheRegistryOfTheirTag verifies that a
// tagged counter added to by value and one added to through a handle are those
// registered under their tags and names, with as many values, that only the
// worker the round ran on counts, and that one name in two registries is two
// counters.
func Test_Tally_TaggedCounters_CountInTheRegistryOfTheirTag(t *testing.T) {
	bed := newBed(t)
	inst := bed.tallyInstance("config", 7)
	bed.serveBeforeForward(inst)
	bed.run(1, arpFrames(5)...)

	for _, tc := range []struct {
		name    string
		tag     string
		counter string
		want    [][]uint64
	}{
		{
			name:    "packets of an even first byte by value",
			tag:     "rules",
			counter: "even",
			want:    [][]uint64{{0, 0}, packetsAndBytes(3, 180), {0, 0}, {0, 0}},
		},
		{
			name:    "packets of an odd first byte by value",
			tag:     "rules",
			counter: "odd",
			want:    [][]uint64{{0, 0}, packetsAndBytes(2, 120), {0, 0}, {0, 0}},
		},
		{
			name:    "counter by handle of the same name in another registry",
			tag:     "routes",
			counter: "even",
			want:    [][]uint64{{0}, {15}, {0}, {0}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, bed.taggedCounter(inst, tc.tag, tc.counter))
		})
	}
}

// Test_Tally_CountersById_CountUnderTheIdsTheRegistrarGave verifies that the
// counters of a registry picked by id through the handle resolved at commit
// are those the registrar registered under their names, a name given twice
// once, that an id past them counts nowhere and that only the worker the round
// ran on counts.
func Test_Tally_CountersById_CountUnderTheIdsTheRegistrarGave(t *testing.T) {
	bed := newBed(t)
	inst := bed.tallyInstance("config", 7)
	bed.serveBeforeForward(inst)
	// First bytes 0 to 4 pick ids 0, 1, 2, 3 and 0; the registrar gave 0 and 1.
	bed.run(1, arpFrames(5)...)

	for _, tc := range []struct {
		name    string
		counter string
		want    [][]uint64
	}{
		{
			name:    "first name, id 0",
			counter: "wide",
			want:    [][]uint64{{0, 0}, packetsAndBytes(2, 120), {0, 0}, {0, 0}},
		},
		{
			name:    "second name, id 1",
			counter: "narrow",
			want:    [][]uint64{{0, 0}, packetsAndBytes(1, 60), {0, 0}, {0, 0}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, bed.taggedCounter(inst, "lanes", tc.counter))
		})
	}
}

// Test_Tally_TaggedCounters_StayOutOfTheModuleCounters verifies that the
// counters of the tagged registries are not among the module's own counters,
// which list one of their own asked beside them.
func Test_Tally_TaggedCounters_StayOutOfTheModuleCounters(t *testing.T) {
	bed := newBed(t)
	inst := bed.tallyInstance("config", 7)
	bed.serveBeforeForward(inst)

	require.Equal(t, []string{"held"}, bed.moduleCounterNames(inst, "even", "odd", "held"))
}

// Test_Tally_TaggedCounters_CarryOverToANewConfiguration verifies that the
// values of a tagged counter carry over to a configuration of the same name
// that replaces the one that counted: the packets counted before the
// replacement and after it add up.
func Test_Tally_TaggedCounters_CarryOverToANewConfiguration(t *testing.T) {
	bed := newBed(t)
	inst := bed.tallyInstance("config", 7)
	bed.serveBeforeForward(inst)
	bed.run(1, arpFrames(2)...)
	replacement := bed.tallyInstance("config", 7)
	replacement.path = inst.path
	bed.publishModules(replacement)

	bed.run(1, arpFrames(2)...)

	require.Equal(
		t,
		[][]uint64{{0, 0}, packetsAndBytes(2, 120), {0, 0}, {0, 0}},
		bed.taggedCounter(replacement, "rules", "even"),
	)
}

// An explicitly empty registry retains counters for one replacement, not two.
// Packets processed while it is empty must not increment the carried counters.
func Test_Tally_TaggedCounters_CarryAcrossEmptyRegistry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		absent  int
		packets int
	}{
		{name: "one empty replacement retains values", absent: 1, packets: 2},
		{name: "two empty replacements expire values", absent: 2, packets: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bed := newBed(t)
			inst := bed.tallyInstance("config", 7)
			bed.serveBeforeForward(inst)
			bed.run(1, arpFrames(1)...)
			for range tc.absent {
				empty := bed.tallyInstanceOf(inst.name, 7, false)
				empty.path = inst.path
				bed.publishModules(empty)
				bed.run(1, arpFrames(1)...)
			}
			restored := bed.tallyInstance(inst.name, 7)
			restored.path = inst.path
			bed.publishModules(restored)
			bed.run(1, arpFrames(1)...)

			require.Equal(t,
				[][]uint64{{0, 0}, packetsAndBytes(tc.packets, tc.packets*60), {0, 0}, {0, 0}},
				bed.taggedCounter(restored, "lanes", "wide"),
			)
		})
	}
}

// perWorkerValues returns a single-value counter of every worker of a bed,
// zero except for the given workers.
func perWorkerValues(values map[int]uint64) [][]uint64 {
	counter := make([][]uint64, 0, workerCount)
	for worker := range workerCount {
		counter = append(counter, []uint64{values[worker]})
	}
	return counter
}

// Test_Tally_PerWorker_CarriesOverBetweenRounds verifies that a worker's slot
// keeps what the worker's earlier rounds counted: the running sums of two
// rounds of two and three packets on worker 2 run 1 to 5, and no other worker
// counts.
func Test_Tally_PerWorker_CarriesOverBetweenRounds(t *testing.T) {
	bed := newBed(t)
	inst := bed.tallyInstance("config", 7)
	bed.serveBeforeForward(inst)

	bed.run(2, arpFrames(2)...)
	bed.run(2, arpFrames(3)...)

	require.Equal(t, perWorkerValues(map[int]uint64{2: 1 + 2 + 3 + 4 + 5}), bed.counter(inst, "running"))
}

// Test_Tally_PerWorker_HandleReachesItsWorkersSlot verifies that the handle
// the prepare step made is its worker's own slot: each worker's running sums
// follow the packets the traffic counter counted on that worker, and the idle
// workers 0 and 2 count nothing.
func Test_Tally_PerWorker_HandleReachesItsWorkersSlot(t *testing.T) {
	bed := newBed(t)
	inst := bed.tallyInstance("config", 7)
	bed.serveBeforeForward(inst)

	bed.run(1, arpFrames(3)...)
	bed.run(3, arpFrames(2)...)

	traffic := bed.counter(inst, "traffic")
	require.Len(t, traffic, workerCount)
	want := make([][]uint64, 0, workerCount)
	for _, row := range traffic {
		packets := row[0]
		want = append(want, []uint64{packets * (packets + 1) / 2})
	}
	require.Equal(t, perWorkerValues(map[int]uint64{1: 1 + 2 + 3, 3: 1 + 2}), want)
	require.Equal(t, want, bed.counter(inst, "running"))
}

// Test_Tally_PerWorker_KeepsWorkersApart verifies that each worker counts in a
// slot of its own: three packets on worker 1, then two on worker 2, sum to 1
// to 3 and 1 to 2.
func Test_Tally_PerWorker_KeepsWorkersApart(t *testing.T) {
	bed := newBed(t)
	inst := bed.tallyInstance("config", 7)
	bed.serveBeforeForward(inst)

	bed.run(1, arpFrames(3)...)
	bed.run(2, arpFrames(2)...)

	require.Equal(t, perWorkerValues(map[int]uint64{1: 1 + 2 + 3, 2: 1 + 2}), bed.counter(inst, "running"))
}

// Test_Tally_PerWorker_RefusedFreeKeepsSlots verifies that refusing to free
// a live configuration loses neither its memory nor either worker's progress.
func Test_Tally_PerWorker_RefusedFreeKeepsSlots(t *testing.T) {
	bed := newBed(t)
	inst := bed.tallyInstance("config", 7)
	bed.serveBeforeForward(inst)
	bed.run(1, arpFrames(2)...)
	bed.run(2, arpFrames(1)...)
	before := bed.counter(inst, "running")
	require.Equal(t, perWorkerValues(map[int]uint64{1: 1 + 2, 2: 1}), before)
	used := bed.used()

	err := inst.config.Free()

	require.ErrorIs(t, err, cpconfig.ErrStillReferenced)
	require.Equal(t, used, bed.used())
	bed.publishModules(bed.forwardInstance())
	before = bed.counter(inst, "running")
	bed.run(1, arpFrames(1)...)
	bed.run(2, arpFrames(1)...)
	growth := counterGrowth(t, before, bed.counter(inst, "running"))
	require.Equal(t, perWorkerValues(map[int]uint64{1: 3, 2: 2}), growth)
}

// Test_Tally_PerWorker_RestartsWithANewConfiguration verifies that the slots
// live as long as their configuration: after a configuration of the same name
// replaces the one that counted two packets, two more packets add running sums
// of 1 and 2 again.
func Test_Tally_PerWorker_RestartsWithANewConfiguration(t *testing.T) {
	bed := newBed(t)
	inst := bed.tallyInstance("config", 7)
	bed.serveBeforeForward(inst)
	bed.run(1, arpFrames(2)...)
	replacement := bed.tallyInstance("config", 7)
	replacement.path = inst.path
	bed.publishModules(replacement)
	before := bed.counter(replacement, "running")

	bed.run(1, arpFrames(1)...)

	first := counterGrowth(t, before, bed.counter(replacement, "running"))
	require.Equal(t, perWorkerValues(map[int]uint64{1: 1}), first)
	bed.run(1, arpFrames(1)...)
	growth := counterGrowth(t, before, bed.counter(replacement, "running"))
	require.Equal(t, perWorkerValues(map[int]uint64{1: 1 + 2}), growth)
}

// Test_Tally_PerWorker_SizedByTheWorkers verifies that the slot per worker of
// a configuration takes more memory on a dataplane of more workers, and that
// freeing the configuration gives all of it back.
func Test_Tally_PerWorker_SizedByTheWorkers(t *testing.T) {
	used := map[uint64]uint64{}
	for _, workers := range []uint64{1, workerCount} {
		bed := newBed(t, withWorkers(workers))
		inst := bed.tallyInstance("config", 7)
		used[workers] = bed.used()

		require.NoError(t, inst.config.Free())

		require.Equal(t, bed.baseline, bed.agent.FreeSize(), "%d workers", workers)
	}
	require.Greater(t, used[workerCount], used[1])
}

// Test_Tally_Build_NameWithNUL_IsInvalidName verifies that a configuration
// name that holds a NUL is refused instead of being cut short at it.
func Test_Tally_Build_NameWithNUL_IsInvalidName(t *testing.T) {
	bed := newBed(t)

	_, err := sdkfixture.NewTallyConfig(bed.agent, "con\x00fig", 7, true)

	require.ErrorIs(t, err, cpconfig.ErrInvalidName)
}

// Test_Tally_Build_EachAllocationRefused_ReturnsMemoryToBaseline verifies
// that a build refused at any of its allocations, those of its registries
// and its worker slots included, refuses as exhausted and gives back all it
// took.
func Test_Tally_Build_EachAllocationRefused_ReturnsMemoryToBaseline(t *testing.T) {
	bed := newBed(t)

	sweepAllocations(t, bed.agent, func(owner *agent.Agent) (func() error, error) {
		config, err := sdkfixture.NewTallyConfig(owner, "config", 7, true)
		if err != nil {
			return nil, err
		}
		seen := &config.Body().Seen
		require.Equal(t, owner.Instance.Dp.WorkerCount, seen.Workers)
		require.False(t, seen.Slots.IsNil())
		return config.Free, nil
	})
}

// Test_Fixture_DeviceResolution_ByTheGeneration verifies that the device of a
// configuration resolves as a target of the generation when the generation has
// it, as an output or as an input target, and does not when the generation
// lacks it.
func Test_Fixture_DeviceResolution_ByTheGeneration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   uint64
		device string
		want   fate
	}{
		{name: "device of the generation as output target", mode: sdkfixture.FixtureModeResolve, device: "port0", want: fateOutput},
		{name: "device of the generation as input target", mode: sdkfixture.FixtureModeResolveInput, device: "port0", want: fateOutput},
		{name: "absent device as output target", mode: sdkfixture.FixtureModeResolve, device: "absent", want: fateDrop},
		{name: "absent device as input target", mode: sdkfixture.FixtureModeResolveInput, device: "absent", want: fateDrop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bed := newBed(t)
			options := fixtureOf(tc.mode)
			options.device = tc.device
			bed.serveBeforeForward(bed.fixtureInstance(options))
			frames := arpFrames(1)

			result := bed.run(0, frames...)

			require.Equal(t, []fate{tc.want}, fatesOf(result, frames))
		})
	}
}

// Test_Fixture_RedirectToOutput_EndsOnTheTransmitList verifies that a packet
// redirected to the output of a device and passed by the pipeline there ends on
// the transmit list.
func Test_Fixture_RedirectToOutput_EndsOnTheTransmitList(t *testing.T) {
	bed := newBed(t)
	bed.serve([]*instance{bed.forwardInstance()}, []*instance{bed.tapInstance("tap")})
	frames := arpFrames(3)

	result := bed.run(0, frames...)

	require.Equal(t, frames, result.Output)
}

// Test_Fixture_RedirectToOutput_ReachesTheOutputPipeline verifies that a packet
// redirected to the output of a device runs the pipeline of that output.
func Test_Fixture_RedirectToOutput_ReachesTheOutputPipeline(t *testing.T) {
	bed := newBed(t)
	tap := bed.tapInstance("tap")
	bed.serve([]*instance{bed.forwardInstance()}, []*instance{tap})
	bed.run(0, arpFrames(3)...)

	require.Equal(t, packetsAndBytes(3, 180), bed.counter(tap, "rx")[0])
}

// Test_Fixture_RedirectToInput_EndsOnTheTransmitList verifies that a packet
// redirected to the input of a device and passed by the pipeline there ends on
// the transmit list, marked by the module that redirected it.
func Test_Fixture_RedirectToInput_EndsOnTheTransmitList(t *testing.T) {
	bed := newBed(t)
	bed.serve(
		[]*instance{
			bed.fixtureInstance(fixtureOf(sdkfixture.FixtureModeReenter)),
			bed.tapInstance("second"),
			bed.forwardInstance(),
		},
		nil,
	)
	marked := arpFrames(2)
	marked[0][0] |= 0x80
	marked[1][0] |= 0x80

	result := bed.run(0, arpFrames(2)...)

	require.Equal(t, marked, result.Output)
}

// Test_Fixture_RedirectToInput_RunsTheInputPipelineAgain verifies that a packet
// redirected to the input of a device runs the input pipeline from its first
// module again: each of the two packets passes the redirecting module twice.
func Test_Fixture_RedirectToInput_RunsTheInputPipelineAgain(t *testing.T) {
	bed := newBed(t)
	first := bed.fixtureInstance(fixtureOf(sdkfixture.FixtureModeReenter))
	bed.serve([]*instance{first, bed.tapInstance("second"), bed.forwardInstance()}, nil)
	bed.run(0, arpFrames(2)...)

	require.Equal(t, packetsAndBytes(4, 240), bed.counter(first, "rx")[0])
}

// Test_Fixture_RedirectToInput_PassesTheFollowingModuleOnce verifies that the
// module after the redirecting one sees each packet once: the redirect leaves
// the first pass before it and the marked second pass reaches it.
func Test_Fixture_RedirectToInput_PassesTheFollowingModuleOnce(t *testing.T) {
	bed := newBed(t)
	second := bed.tapInstance("second")
	bed.serve(
		[]*instance{bed.fixtureInstance(fixtureOf(sdkfixture.FixtureModeReenter)), second, bed.forwardInstance()},
		nil,
	)
	bed.run(0, arpFrames(2)...)

	require.Equal(t, packetsAndBytes(2, 120), bed.counter(second, "rx")[0])
}
