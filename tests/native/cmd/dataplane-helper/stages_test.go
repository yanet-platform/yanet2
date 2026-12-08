//go:build cgo && linux && (amd64 || arm64)

package main

import (
	"math"
	"net"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenshm"
)

// The worklist states and the never deadline of a device entry, as the
// dataplane's execution contexts define them.
const (
	scheduleReady = 0
	scheduleHome  = 1
	deadlineNever = math.MaxUint64
)

// deadlineNow is the time, in nanoseconds, the deadline scenarios start
// at.
const deadlineNow = uint64(time.Second)

// setNanos installs the harness time of that many nanoseconds.
func setNanos(harness *Harness, nanos uint64) {
	harness.SetCurrentTime(time.Unix(0, int64(nanos)))
}

// deadlineFrame returns an Ethernet frame of an IPv4 header and nothing
// more, which a pass-through dispatch carries without a drop.
func deadlineFrame(t *testing.T) []byte {
	t.Helper()
	return xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02},
			DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01},
			EthernetType: layers.EthernetTypeIPv4,
		},
		&layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.IPv4zero.To4(), DstIP: net.IPv4(192, 0, 2, 1)},
	).Data()
}

// newDeadlineHarness returns a one-worker harness whose port dev0 takes
// input through a pipeline running the blackhole configuration probe,
// whose handler is probed, and has an empty output pipeline, published by
// the native control plane.
func newDeadlineHarness(t *testing.T) *Harness {
	t.Helper()
	harness, err := NewHarness(Config{
		CPMemory:      uint64(32 * datasize.MB),
		DPMemory:      uint64(datasize.MB),
		WorkerCount:   1,
		Devices:       []string{"dev0"},
		Modules:       []string{"blackhole"},
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	instance := harness.NativeInstance(t)
	deliver := cpconfig.WithDelivery(harness.NativeDelivery(t))
	owner, err := agent.Attach(instance, "entry-deadline", uint64(8*datasize.MB))
	require.NoError(t, err)

	require.NoError(t, harness.ProbeHandler("blackhole"))
	probe, err := cpconfig.NewBlackhole(owner, "probe")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{probe}, deliver))
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "function",
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain:  cpconfig.ChainConfig{Name: "chain", Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "probe"}}},
		}},
	}}, deliver))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "input", Functions: []string{"function"}},
		{Name: "output"},
	}, deliver))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:   "dev0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, deliver))
	return harness
}

// workerContext returns the context of the published generation the
// first worker runs, failing the test when it runs another.
func workerContext(t *testing.T, harness *Harness) *layout.ConfigGenEctx {
	t.Helper()
	published := harness.NativeInstance(t).Cp.CpConfigGen.Get()
	context := unsafe.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)[0].Get()
	running, err := harness.WorkerExecutionContext(0)
	require.NoError(t, err)
	require.Equal(t, uintptr(unsafe.Pointer(context)), running, "the worker runs the published generation")
	return context
}

// deviceEntries returns the input and output entries of the device of
// the index in the context.
func stageDeviceEntries(context *layout.ConfigGenEctx, device int) (*layout.DeviceEntryEctx, *layout.DeviceEntryEctx) {
	built := unsafe.Slice(context.DevicePtrs.Get(), context.DeviceCount)[device].Get()
	return built.InputPipelines.Get(), built.OutputPipelines.Get()
}

// firstModule returns the context of the first module the entry's first
// pipeline runs.
func firstModule(entry *layout.DeviceEntryEctx) *layout.ModuleEctx {
	pipeline := entry.PipelinePtrs.Get().Get()
	function := pipeline.FunctionPtrs.Get().Get()
	chain := function.ChainPtrs.Get().Get()
	return chain.ModulePtrs.Get().Get()
}

// handlerCalls reads the calls of a harness's probed handlers.
type handlerCalls struct {
	seen int
}

// Next returns the calls the reads before did not return.
func (m *handlerCalls) Next(t *testing.T, harness *Harness) []HandlerCall {
	t.Helper()
	calls, err := harness.HandlerCalls()
	require.NoError(t, err)
	fresh := calls[m.seen:]
	m.seen = len(calls)
	return fresh
}

// Test_HarnessStages_EntryDeadline verifies the device-entry deadline
// rules of the dataplane's scheduler on a generation the native control
// plane published.
//
// Every entry is armed at zero when the generation applies; every
// invocation, by packets or not, consumes the armed deadline, and the
// module running in it observes the executing entry; an arm only ever
// lowers the entry's deadline and the context's earliest one; idle rounds
// skip unarmed and future-deadline entries, packets wake idle entries,
// the due sweep moves exactly the entries whose deadline arrived onto the
// ready list without consuming it, and a stage runs such an entry once.
func Test_HarnessStages_EntryDeadline(t *testing.T) {
	harness := newDeadlineHarness(t)
	setNanos(harness, deadlineNow)
	require.NoError(t, harness.BeginRound(0))
	context := workerContext(t, harness)
	input, output := stageDeviceEntries(context, 0)
	require.Zero(t, input.DeadlineNs, "the input entry is armed at zero on apply")
	require.Zero(t, output.DeadlineNs, "the output entry is armed at zero on apply")
	require.Zero(t, context.NearestDeadlineNs, "the earliest deadline is zero on apply")
	stage := Stage{}
	var calls handlerCalls

	// An invocation by a packet far before the deadline consumes it.
	require.NoError(t, harness.ArmEntry(stage, deadlineNow+100_000))
	_, err := harness.RunStage(stage, deadlineFrame(t))
	require.NoError(t, err)
	require.Equal(t, uint64(deadlineNever), input.DeadlineNs, "an invocation consumes the armed deadline")
	require.Equal(t, []HandlerCall{{
		Entry:      harness.Offset(unsafe.Pointer(input)),
		ModuleEctx: harness.Offset(unsafe.Pointer(firstModule(input))),
	}}, calls.Next(t, harness), "the module observes the executing entry and its own context")
	require.Zero(t, context.CurrentEntry, "no entry executes after the invocation")

	// From the never deadline an arm only lowers it.
	for _, deadline := range []uint64{deadlineNow + 1000, deadlineNow + 500, deadlineNow + 900} {
		require.NoError(t, harness.ArmEntry(stage, deadline))
	}
	require.Equal(t, deadlineNow+500, input.DeadlineNs, "an arm never raises the deadline")
	require.Zero(t, context.NearestDeadlineNs, "the earliest deadline keeps the output entry's arm on apply")

	// A round past every deadline runs both entries and arms none.
	setNanos(harness, deadlineNow+2000)
	_, err = harness.HandleFramesOnDevice(0, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(deadlineNever), input.DeadlineNs, "a due invocation consumes the lowered deadline")
	require.Equal(t, uint64(deadlineNever), output.DeadlineNs, "a due invocation consumes the deadline of apply")
	require.Equal(t, uint64(deadlineNever), context.NearestDeadlineNs, "the sweep recomputes the earliest deadline")
	calls.Next(t, harness)

	// Idle rounds with no packets and no armed deadline skip the entry.
	for range 3 {
		_, err = harness.HandleFramesOnDevice(0, 0)
		require.NoError(t, err)
	}
	require.Empty(t, calls.Next(t, harness), "idle rounds must not invoke an unarmed entry")

	// A full round before an armed deadline neither invokes the entry nor
	// clears the earliest deadline.
	require.NoError(t, harness.ArmEntry(stage, deadlineNow+3000))
	setNanos(harness, deadlineNow+2500)
	_, err = harness.HandleFramesOnDevice(0, 0)
	require.NoError(t, err)
	require.Empty(t, calls.Next(t, harness), "a future deadline must not invoke an idle entry early")
	require.Equal(t, deadlineNow+3000, context.NearestDeadlineNs, "a future deadline stays the earliest")

	// The sweep alone, before the deadline, moves nothing.
	require.NoError(t, harness.ArmDue(0))
	require.Equal(t, uint8(scheduleHome), input.ScheduleList, "a future deadline keeps its entry home")
	require.Equal(t, deadlineNow+3000, context.NearestDeadlineNs, "a future deadline sweep keeps the earliest")

	// At the deadline it moves the due entry alone, keeping its deadline.
	setNanos(harness, deadlineNow+3000)
	require.NoError(t, harness.ArmDue(0))
	require.Equal(t, uint8(scheduleReady), input.ScheduleList, "a due deadline makes its entry ready")
	require.Equal(t, deadlineNow+3000, input.DeadlineNs, "the sweep does not consume the deadline")
	require.Equal(t, uint8(scheduleHome), output.ScheduleList, "an entry without an arm stays home")
	require.Equal(t, uint64(deadlineNever), context.NearestDeadlineNs, "the sweep recomputes the earliest deadline")

	// A stage runs the ready entry once and consumes its deadline.
	_, err = harness.RunStage(stage, deadlineFrame(t))
	require.NoError(t, err)
	require.Equal(t, uint64(deadlineNever), input.DeadlineNs, "the invocation consumes the deadline")
	ran := calls.Next(t, harness)
	require.Len(t, ran, 1, "the ready entry runs once")
	require.Equal(t, harness.Offset(unsafe.Pointer(input)), ran[0].Entry)

	// A packet wakes an idle entry without an armed deadline.
	_, err = harness.HandleFramesOnDevice(0, 0, deadlineFrame(t))
	require.NoError(t, err)
	ran = calls.Next(t, harness)
	require.Len(t, ran, 1, "a packet wakes an idle entry without a deadline")
	require.Equal(t, harness.Offset(unsafe.Pointer(input)), ran[0].Entry)
}

// newTrafgenHarness returns a one-worker harness whose generator gen0
// replays one frame at the rate, its input and output pipelines empty,
// published by the native control plane.
func newTrafgenHarness(t *testing.T, ratePps uint64) *Harness {
	t.Helper()
	harness, err := NewHarness(Config{
		CPMemory:      uint64(32 * datasize.MB),
		DPMemory:      uint64(datasize.MB),
		WorkerCount:   1,
		DevicesToLoad: []string{"trafgen"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	instance := harness.NativeInstance(t)
	deliver := cpconfig.WithDelivery(harness.NativeDelivery(t))
	owner, err := agent.Attach(instance, "trafgen", uint64(8*datasize.MB))
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{Name: "input"}, {Name: "output"}}, deliver))
	frame := deadlineFrame(t)
	device, err := trafgenshm.NewDevice(owner, cpconfig.DeviceConfig{
		Name:   "gen0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	}, trafgenshm.Frames{Data: frame, Lengths: []uint32{uint32(len(frame))}}, ratePps)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, deliver))
	return harness
}

// emitted returns how many frames a full round at the time put out or
// dropped.
func emitted(t *testing.T, harness *Harness, nanos uint64) int {
	t.Helper()
	setNanos(harness, nanos)
	result, err := harness.HandleFramesOnDevice(0, 0)
	require.NoError(t, err)
	return len(result.Output) + len(result.Drop)
}

// Test_HarnessStages_TrafgenRearm verifies that a generator re-arms its
// input entry on every run, for one packet interval from its own time,
// so it keeps sourcing frames without a forced poll.
//
// At 1000 pps on one worker one packet's credit takes a millisecond.
func Test_HarnessStages_TrafgenRearm(t *testing.T) {
	harness := newTrafgenHarness(t, 1000)
	const interval = uint64(time.Millisecond)
	setNanos(harness, deadlineNow)
	require.NoError(t, harness.BeginRound(0))
	input, _ := stageDeviceEntries(workerContext(t, harness), 0)

	// The first run anchors the pacer and arms one interval ahead.
	emitted(t, harness, deadlineNow)
	require.Equal(t, deadlineNow+interval, input.DeadlineNs, "the generator arms one packet interval ahead")

	setNanos(harness, deadlineNow+interval/2)
	require.NoError(t, harness.ArmDue(0))
	require.Equal(t, uint8(scheduleHome), input.ScheduleList, "the arm does not fire before its deadline")
	setNanos(harness, deadlineNow+interval)
	require.NoError(t, harness.ArmDue(0))
	require.Equal(t, uint8(scheduleReady), input.ScheduleList, "the arm makes the entry ready at its deadline")

	require.Equal(t, 2, emitted(t, harness, deadlineNow+2*interval), "two intervals pay for two frames")
	require.Equal(t, deadlineNow+3*interval, input.DeadlineNs, "the emitting run arms from its own time")
}

// Test_HarnessStages_TrafgenRemainder verifies that a packet rate that
// does not divide a second rounds the wake-up up, so the wake that fires
// affords the packet it fires for.
//
// At 3 pps a packet costs a billion credit, which a truncated interval
// of 333333333 nanoseconds falls one short of.
func Test_HarnessStages_TrafgenRemainder(t *testing.T) {
	harness := newTrafgenHarness(t, 3)
	const interval = uint64(333333334)
	setNanos(harness, deadlineNow)
	require.NoError(t, harness.BeginRound(0))
	input, _ := stageDeviceEntries(workerContext(t, harness), 0)

	emitted(t, harness, deadlineNow)
	require.Equal(t, deadlineNow+interval, input.DeadlineNs, "the anchor arm rounds the interval up")

	require.Equal(t, 1, emitted(t, harness, deadlineNow+interval), "the wake at the rounded arm affords one frame")
	require.Equal(t, deadlineNow+2*interval-1, input.DeadlineNs, "the next arm counts the leftover credit")
}
