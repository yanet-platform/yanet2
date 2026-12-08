//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routeshm"
)

// Test_Dataplane_AttachAgent_PreservesLargestBlock verifies that a full
// block reserved from the helper's zone stays usable in the client's view.
func Test_Dataplane_AttachAgent_PreservesLargestBlock(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{CPMemory: 2 * shmalloc.MaxSize})
	owner := dataplane.AttachAgent(t, "largest-block", shmalloc.MaxSize)
	allocator := &owner.Agent.BlockAllocator
	block := shmalloc.Alloc(allocator, shmalloc.MaxSize)
	require.NotNil(t, block)
	shmalloc.Free(allocator, block, shmalloc.MaxSize)
}

// faultTimeout is the reply timeout of the tests of a helper that never
// answers, long enough for the helper to start under a sanitizer.
const faultTimeout = time.Second

// allocatorDataplane uses a second file mapping for all control-plane writes.
func allocatorDataplane(t testing.TB, config nativetest.Config) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	return allocatorDataplaneWithLimit(t, config, uint64(8*datasize.MB))
}

// allocatorDataplaneWithLimit keeps the helper and allocator views aligned so
// the agent can use an entire reserved block.
func allocatorDataplaneWithLimit(t testing.TB, config nativetest.Config, limit uint64) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, config)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	file, err := os.OpenFile(files[0], os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	memory, err := helperproto.MapStorage(file, dataplane.Instance().Dp.StorageSize, shmalloc.MaxAlign)
	require.NoError(t, err)
	t.Cleanup(func() {
		nativetest.Unpoison(memory.Bytes)
		require.NoError(t, memory.Close())
	})
	alias, err := zone.FromMemory(memory.Bytes)
	require.NoError(t, err)
	instance := alias.Instances[0]
	require.NotSame(t, dataplane.Instance().Dp, instance.Dp)
	owner, err := agent.Attach(instance, "alias-owner", limit)
	require.NoError(t, err)
	require.NoError(t, dataplane.UseAllocatorMapping(instance))
	return dataplane, owner
}

// Test_Dataplane_UseAllocatorMapping_PreservesLargestBlock verifies that a full
// block stays usable when a second mapping owns the allocator.
func Test_Dataplane_UseAllocatorMapping_PreservesLargestBlock(t *testing.T) {
	_, owner := allocatorDataplaneWithLimit(t, nativetest.Config{CPMemory: 2 * shmalloc.MaxSize}, shmalloc.MaxSize)
	allocator := &owner.Agent.BlockAllocator
	block := shmalloc.Alloc(allocator, shmalloc.MaxSize)
	require.NotNil(t, block)
	shmalloc.Free(allocator, block, shmalloc.MaxSize)
}

// Test_Dataplane_UseAllocatorMapping verifies that publication and offsets use
// the borrowed allocator mapping and it cannot be switched again afterwards.
func Test_Dataplane_UseAllocatorMapping(t *testing.T) {
	dataplane, owner := allocatorDataplane(t, nativetest.Config{Modules: []string{"blackhole"}})
	require.Same(t, owner.Instance, dataplane.Instance())
	require.ErrorContains(t, dataplane.UseAllocatorMapping(owner.Instance), "already selected")
	module, err := cpconfig.NewBlackhole(owner, "alias-module")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module}, cpconfig.WithDelivery(dataplane.Deliver)))
	generation, err := owner.Instance.Pin()
	require.NoError(t, err)
	require.NotZero(t, dataplane.Offset(t, unsafe.Pointer(generation.Gen)))
	generation.Release()
	require.NoError(t, cpconfig.DeleteModule(owner.Instance, "blackhole", "alias-module", cpconfig.WithDelivery(dataplane.Deliver)))
	require.NoError(t, cpconfig.FreeBlackhole(module))
}

// Test_Dataplane_UseAllocatorMappingRejectsGeometry verifies that invalid
// mappings do not replace the original instance or prevent a later selection.
func Test_Dataplane_UseAllocatorMappingRejectsGeometry(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	original := dataplane.Instance()
	for _, instance := range []*zone.Instance{nil, {}, {Index: 1}, {Dp: &layout.DpConfig{StorageSize: 1}, Cp: &layout.CpConfig{}}} {
		require.Error(t, dataplane.UseAllocatorMapping(instance))
		require.Same(t, original, dataplane.Instance())
	}
	invalid := &zone.Instance{Dp: original.Dp, Cp: (*layout.CpConfig)(unsafe.Add(unsafe.Pointer(original.Cp), 8))}
	require.ErrorContains(t, dataplane.UseAllocatorMapping(invalid), "different storage geometry")
	require.Same(t, original, dataplane.Instance())
	require.NoError(t, dataplane.UseAllocatorMapping(original))
}

// Test_Dataplane_UseAllocatorMappingRejectsForeignStorage verifies that storage
// of the same geometry in a different file is refused and the selected mapping
// stays as it was.
func Test_Dataplane_UseAllocatorMappingRejectsForeignStorage(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	foreign := nativetest.NewDataplane(t, nativetest.Config{})
	original := dataplane.Instance()
	require.Equal(t, original.Dp.StorageSize, foreign.Instance().Dp.StorageSize)
	require.ErrorContains(t, dataplane.UseAllocatorMapping(foreign.Instance()), "different storage")
	require.Same(t, original, dataplane.Instance())
	require.NoError(t, dataplane.UseAllocatorMapping(original))
}

// recorder is a test the client fails in place of the real one, so a test
// can check that a failure reaches it.
//
// It embeds the real test for what the client and require do not call.
// Fatal failures stop the goroutine, as they stop a test, and cleanups run
// when the test asks.
type recorder struct {
	testing.TB
	mu       sync.Mutex
	failures []string
	errors   []error
	logs     []string
	cleanups []func()
}

func (m *recorder) Helper() {}

func (m *recorder) Errorf(format string, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failures = append(m.failures, fmt.Sprintf(format, args...))
	for _, arg := range args {
		if err, ok := arg.(error); ok {
			m.errors = append(m.errors, err)
		}
	}
}

func (m *recorder) Fatalf(format string, args ...any) {
	m.Errorf(format, args...)
	runtime.Goexit()
}

func (m *recorder) FailNow() {
	m.Errorf("failed")
	runtime.Goexit()
}

func (m *recorder) Failed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.failures) != 0
}

func (m *recorder) Logf(format string, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logs = append(m.logs, fmt.Sprintf(format, args...))
}

func (m *recorder) Cleanup(cleanup func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleanups = append(m.cleanups, cleanup)
}

// Failures returns every failure recorded, one per line.
func (m *recorder) Failures() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.failures, "\n")
}

// FailedWith reports whether a failure was formatted from an error that
// is the target, as errors.Is matches it.
func (m *recorder) FailedWith(target error) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, err := range m.errors {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// HelperFailure returns the first failure of the helper process the
// test failed with.
func (m *recorder) HelperFailure(t *testing.T) *nativetest.HelperError {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, err := range m.errors {
		if failure, ok := errors.AsType[*nativetest.HelperError](err); ok {
			return failure
		}
	}
	require.Fail(t, "no failure of the helper", "failures: %s", strings.Join(m.failures, "\n"))
	return nil
}

// Logs returns every log line recorded.
func (m *recorder) Logs() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.logs, "\n")
}

// record runs a test body against a recorder, as the testing package runs
// a test: in a goroutine of its own, then its cleanups in reverse order.
func record(t *testing.T, body func(t testing.TB)) *recorder {
	m := &recorder{TB: t}
	runToEnd(func() { body(m) })
	for {
		m.mu.Lock()
		count := len(m.cleanups)
		if count == 0 {
			m.mu.Unlock()
			return m
		}
		cleanup := m.cleanups[count-1]
		m.cleanups = m.cleanups[:count-1]
		m.mu.Unlock()
		runToEnd(cleanup)
	}
}

// runToEnd runs a function in a goroutine and returns when it returned or
// stopped, as a fatal failure stops it.
func runToEnd(fn func()) {
	var group sync.WaitGroup
	group.Go(fn)
	group.Wait()
}

// helperFailure returns the failure of the helper process an error is.
func helperFailure(t *testing.T, err error) *nativetest.HelperError {
	t.Helper()
	failure, ok := errors.AsType[*nativetest.HelperError](err)
	require.True(t, ok, "not a failure of the helper: %v", err)
	return failure
}

// signalOf returns the signal that ended a process, or zero.
func signalOf(state *os.ProcessState) syscall.Signal {
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return 0
	}
	return status.Signal()
}

// udpFrame returns an Ethernet frame of an IPv4 UDP datagram without
// payload, which the dataplane parses.
func udpFrame(t *testing.T) []byte {
	return udpFrameWithTTL(t, 64)
}

// udpFrameWithTTL builds a UDP frame with a chosen IPv4 hop budget.
func udpFrameWithTTL(t *testing.T, ttl uint8) []byte {
	t.Helper()
	ip := &layers.IPv4{
		Version:  4,
		TTL:      ttl,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.IPv4(192, 0, 2, 1),
		DstIP:    net.IPv4(198, 51, 100, 1),
	}
	udp := &layers.UDP{SrcPort: 12345, DstPort: 53}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02},
			DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01},
			EthernetType: layers.EthernetTypeIPv4,
		},
		ip,
		udp,
	).Data()
}

// publishPipeline publishes through the dataplane a plain device whose
// input runs the pipeline, of functions running the chains of modules.
func publishPipeline(t testing.TB, dataplane *nativetest.Dataplane, modules []*layout.CpModule, owner *agent.Agent, chains ...cpconfig.ChainConfig) {
	t.Helper()
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	if len(modules) != 0 {
		require.NoError(t, cpconfig.UpdateModules(instance, modules, deliver))
	}
	var functions []string
	for _, chain := range chains {
		require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
			Name:   chain.Name,
			Chains: []cpconfig.FunctionChainConfig{{Chain: chain, Weight: 1}},
		}}, deliver))
		functions = append(functions, chain.Name)
	}
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "input", Functions: functions},
		{Name: "output"},
	}, deliver))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, deliver))
}

// newDataplane starts two workers with a plain port and optional extra
// ports, loads forward and blackhole modules, and attaches an agent.
func newDataplane(t testing.TB, extraDevices ...string) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     2,
		Devices:     append([]string{"port0"}, extraDevices...),
		Modules:     []string{"blackhole", "forward"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "native", uint64(8*datasize.MB))
	require.NoError(t, err)
	return dataplane, owner
}

// Test_Dataplane_Round_DropsThroughPublishedBlackhole verifies that a
// topology Go published and the helper delivered runs in the helper's
// rounds: a blackhole on the device's input drops every frame.
func Test_Dataplane_Round_DropsThroughPublishedBlackhole(t *testing.T) {
	dataplane, owner := newDataplane(t)
	module, err := cpconfig.NewBlackhole(owner, "sink")
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name:    "drop",
		Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "sink"}},
	})

	frame := udpFrame(t)
	result, err := dataplane.Round(1, 0, frame, frame)

	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{frame, frame}, result.Drop)
}

// Test_Dataplane_MeasureRounds_RestoresPayloadOnSelectedDevice verifies
// that each recycled packet enters its own port and a decremented TTL
// survives between rounds only when payload restoration is disabled.
func Test_Dataplane_MeasureRounds_RestoresPayloadOnSelectedDevice(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices: []string{"port0", "port1"}, Modules: []string{"route"},
		DeviceTypes: []string{"plain"}, ObjectTypes: []string{"route_fib"},
	})
	owner := dataplane.AttachAgent(t, "bench-test", uint64(8*datasize.MB))
	table, err := routeshm.NewFIB(owner, "route0", nil, slices.Values([]routeshm.Entry{}))
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{table}, cpconfig.WithDelivery(dataplane.Deliver)))
	module, _, err := routeshm.NewModule(owner, "route0", nil)
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name: "lookup", Modules: []cpconfig.ChainModuleConfig{{Type: "route", Name: "route0"}},
	})
	dataplane.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name: "port1", Input: []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
	})
	short, expired := udpFrameWithTTL(t, 2), udpFrameWithTTL(t, 1)
	frames := [][]byte{short, expired}
	config := nativetest.BenchConfig{DeviceIDs: []uint16{1, 0}, ResetPayload: true}
	elapsed, err := dataplane.MeasureRounds(3, frames, config)
	require.NoError(t, err)
	require.Positive(t, elapsed)
	path := zone.ModulePosition{Device: "port1", Pipeline: "input", Function: "lookup", Chain: "lookup", ModuleType: "route", ModuleName: "route0"}
	dataplane.RequireModuleCounter(t, path, "route_drop_no_route_v4", 3, 3*uint64(len(short)))
	config.ResetPayload = false
	_, err = dataplane.MeasureRounds(3, frames, config)
	require.NoError(t, err)
	dataplane.RequireModuleCounter(t, path, "route_drop_no_route_v4", 4, 4*uint64(len(short)))
	dataplane.RequireModuleCounter(t, path, "route_drop_ttl_expired_v4", 2, 2*uint64(len(short)))
	path.Device = "port0"
	dataplane.RequireModuleCounter(t, path, "route_drop_ttl_expired_v4", 6, 6*uint64(len(expired)))
}

// Test_Dataplane_ParseFrames_OrderedVerdictsWithoutDispatch verifies that
// a parser refusal leaves the other verdicts in order and workers idle.
func Test_Dataplane_ParseFrames_OrderedVerdictsWithoutDispatch(t *testing.T) {
	dataplane, owner := newDataplane(t)
	publishPipeline(t, dataplane, nil, owner)
	before, err := dataplane.Instance().Workers()
	require.NoError(t, err)
	counters, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	valid := udpFrame(t)
	rejected := slices.Clone(valid)
	rejected[14] = 0x44 // IPv4 header length below the five-word minimum.
	for _, invalid := range [][]byte{nil, make([]byte, 65535)} {
		verdicts, err := dataplane.ParseFrames(valid, rejected, invalid)
		require.ErrorIs(t, err, nativetest.ErrRefused)
		require.ErrorIs(t, err, syscall.EINVAL)
		require.Nil(t, verdicts)
	}
	verdicts, err := dataplane.ParseFrames(valid, rejected, rejected, valid, rejected)
	require.NoError(t, err)
	require.Equal(t, []bool{true, false, false, true, false}, verdicts)
	empty, err := dataplane.ParseFrames()
	require.NoError(t, err)
	require.Empty(t, empty)
	after, err := dataplane.Instance().Workers()
	require.NoError(t, err)
	require.Equal(t, before, after)
	current, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, counters, current)
	count, err := dataplane.PoolCount()
	require.NoError(t, err)
	require.Zero(t, count)
}

// Test_Dataplane_SegmentedRound_ExactTailroom verifies that a non-default
// tailroom, an omitted exact entry and the allocation slack survive the trip.
func Test_Dataplane_SegmentedRound_ExactTailroom(t *testing.T) {
	dataplane, owner := newDataplane(t)
	module, err := cpconfig.NewBlackhole(owner, "sink")
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name: "drop", Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "sink"}},
	})
	frame := udpFrame(t)
	segments := [][]byte{frame[:42], frame[42:]}
	result, err := dataplane.SegmentedRoundWithTailroom(1, 0, []uint16{19}, segments, segments)
	require.NoError(t, err)
	require.Equal(t, [][]byte{frame[:42], frame[:42]}, result.Drop)
	require.Len(t, result.DropDescriptors, 2)
	require.EqualValues(t, 19, result.DropDescriptors[0].Tailroom)
	require.Zero(t, result.DropDescriptors[1].Tailroom)
	require.EqualValues(t, 14, result.DropDescriptors[0].NetworkOffset)
	require.EqualValues(t, 34, result.DropDescriptors[0].TransportOffset)
	descriptors := slices.Clone(result.DropDescriptors)

	plain, err := dataplane.SegmentedRound(0, 0, segments, segments)
	require.NoError(t, err)
	require.Len(t, plain.InputSlack, 2)
	require.Positive(t, plain.InputSlack[0])
	require.NotEqual(t, descriptors, plain.DropDescriptors)
	require.Equal(t, descriptors, result.DropDescriptors)
}

// Test_Dataplane_SegmentedRound_PreservesSegmentsAndDispatch verifies that
// worker/device selection and head-only results survive segmented forwarding.
//
// Recirculation drops count the full lengths of three-segment batched frames
// on the selected worker even though results contain only heads.
func Test_Dataplane_SegmentedRound_PreservesSegmentsAndDispatch(t *testing.T) {
	dataplane, owner := newDataplane(t, "port1")
	module, err := forwardshm.NewConfig(owner, "demux", []forwardshm.ForwardRule{{
		Target:  "port0",
		Mode:    forwardshm.ModeOut,
		Counter: "port1",
		Devices: filter.Devices{{Name: "port1"}},
	}})
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name:    "forward",
		Modules: []cpconfig.ChainModuleConfig{{Type: "forward", Name: "demux"}},
	})
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:  "port1",
		Input: []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(
		dataplane.Instance(), []*layout.CpDevice{device}, cpconfig.WithDelivery(dataplane.Deliver),
	))
	published, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	frame := udpFrame(t)
	headLength := 14 + 20 + 8
	head := frame[:headLength]
	segments := [][]byte{head, frame[headLength:]}

	result, err := dataplane.SegmentedRound(1, 1, segments)

	require.NoError(t, err)
	require.Equal(t, [][]byte{head}, result.Output)
	require.Empty(t, result.Drop)
	workers, err := dataplane.Instance().Workers()
	require.NoError(t, err)
	require.Less(t, workers[0].Generation, published)
	require.Equal(t, published, workers[1].Generation)

	result, err = dataplane.SegmentedRound(1, 0, segments)

	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{head}, result.Drop)

	batchFrame := append(udpFrame(t), 0x11, 0x22, 0x33)
	batchFrame[0] = 0x04
	batch := [][][]byte{
		{head, frame[headLength:50], frame[50:]},
		{batchFrame[:headLength], batchFrame[headLength:50], batchFrame[50:]},
	}
	result, err = dataplane.SegmentedRound(1, 1, batch...)

	require.NoError(t, err)
	require.Equal(t, [][]byte{head, batchFrame[:headLength]}, result.Output)
	require.Empty(t, result.Drop)

	loopModule, err := forwardshm.NewConfig(owner, "demux", []forwardshm.ForwardRule{{
		Target:  "port1",
		Mode:    forwardshm.ModeIn,
		Counter: "loop",
	}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(
		dataplane.Instance(), []*layout.CpModule{loopModule}, cpconfig.WithDelivery(dataplane.Deliver),
	))

	result, err = dataplane.SegmentedRound(1, 1, batch...)

	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{head, batchFrame[:headLength]}, result.Drop)

	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	groups, err := generation.Counters([]zone.CounterTag{
		{Key: "device", Value: "port1"},
		{Key: "kind", Value: "device"},
	})
	require.NoError(t, err)
	require.Len(t, groups, 1)
	idx := slices.IndexFunc(groups[0].Counters, func(counter zone.Counter) bool {
		return counter.Name == "input_recirc_drop"
	})
	require.NotEqual(t, -1, idx)
	require.Equal(t,
		[][]uint64{{0, 0}, {2, uint64(len(frame) + len(batchFrame))}},
		groups[0].Counters[idx].Values,
	)
}

// Test_Dataplane_SegmentedRound_InvalidIndexLeavesHelperUsable verifies that
// out-of-range worker and device requests are refused without failing the
// fixture or preventing a later valid round.
func Test_Dataplane_SegmentedRound_InvalidIndexLeavesHelperUsable(t *testing.T) {
	cases := []struct {
		name   string
		worker int
		device uint16
	}{
		{name: "negative worker", worker: -1},
		{name: "worker beyond topology", worker: 2},
		{name: "device beyond topology", device: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, owner := newDataplane(t)
			publishPipeline(t, dataplane, nil, owner)
			frame := udpFrame(t)
			headLength := 14 + 20 + 8
			segments := [][]byte{frame[:headLength], frame[headLength:]}

			result, err := dataplane.SegmentedRound(tc.worker, tc.device, segments)

			require.Nil(t, result)
			require.ErrorIs(t, err, nativetest.ErrRefused)

			result, err = dataplane.SegmentedRound(0, 0, segments)

			require.NoError(t, err)
			require.Empty(t, result.Output)
			require.Equal(t, [][]byte{segments[0]}, result.Drop)
		})
	}
}

// Test_Dataplane_SegmentedRound_InvalidFrameReclaimsBatch verifies that
// failed construction releases every segment and leaves the helper usable.
//
// Sanitized helper teardown detects leaks from the failed chain or from
// packets constructed before it in the same batch.
func Test_Dataplane_SegmentedRound_InvalidFrameReclaimsBatch(t *testing.T) {
	frame := udpFrame(t)
	headLength := 14 + 20 + 8
	valid := [][]byte{frame[:headLength], frame[headLength:]}
	invalidFrame := udpFrame(t)
	invalidFrame[14] = 0x44
	invalid := [][]byte{invalidFrame[:headLength], invalidFrame[headLength:]}
	oversized := make([]byte, 1<<16+len(frame)-headLength)
	copy(oversized, frame[headLength:])
	cases := []struct {
		name    string
		packets [][][]byte
	}{
		{name: "parse-invalid chain", packets: [][][]byte{invalid}},
		{name: "valid prefix then parse-invalid chain", packets: [][][]byte{valid, valid, invalid}},
		{name: "empty segment list", packets: [][][]byte{nil}},
		{name: "valid prefix then empty segment list", packets: [][][]byte{valid, valid, nil}},
		{name: "zero total payload", packets: [][][]byte{{{}, {}}}},
		{name: "valid prefix then zero total payload", packets: [][][]byte{valid, valid, {{}, {}}}},
		{name: "valid prefix then oversized segment", packets: [][][]byte{valid, {frame[:headLength], oversized}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, owner := newDataplane(t)
			publishPipeline(t, dataplane, nil, owner)

			result, err := dataplane.SegmentedRound(0, 0, tc.packets...)

			require.Nil(t, result)
			require.ErrorIs(t, err, nativetest.ErrRefused)

			result, err = dataplane.SegmentedRound(0, 0, valid)

			require.NoError(t, err)
			require.Empty(t, result.Output)
			require.Equal(t, [][]byte{valid[0]}, result.Drop)
		})
	}
}

// Test_Dataplane_Round_EmptyAcknowledgesGenerationAndTime verifies that a
// round without frames makes its worker acknowledge the generation last
// delivered, while the time set reaches every worker at once.
func Test_Dataplane_Round_EmptyAcknowledgesGenerationAndTime(t *testing.T) {
	dataplane, owner := newDataplane(t)
	publishPipeline(t, dataplane, nil, owner)
	published, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	now := time.Unix(1_700_000_000, 5)

	require.NoError(t, dataplane.SetTime(now))
	_, err = dataplane.Round(1, 0)

	require.NoError(t, err)
	workers, err := dataplane.Instance().Workers()
	require.NoError(t, err)
	require.Less(t, workers[0].Generation, published, "the idle worker has not acknowledged")
	require.Equal(t, published, workers[1].Generation)
	current, ok := dataplane.Instance().CurrentTime()
	require.True(t, ok)
	require.Equal(t, uint64(now.UnixNano()), current)
}

// Test_Dataplane_RunStage_RunsDeviceEntry verifies that a stage runs the
// published device entry it names: the device's output entry sends the
// frames out of the port it backs, and its input entry runs the pipeline
// a blackhole drops them in.
func Test_Dataplane_RunStage_RunsDeviceEntry(t *testing.T) {
	dataplane, owner := newDataplane(t)
	module, err := cpconfig.NewBlackhole(owner, "sink")
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name:    "drop",
		Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "sink"}},
	})
	frame := udpFrame(t)

	output, err := dataplane.RunStage(nativetest.Stage{Worker: 1, Output: true}, frame)
	require.NoError(t, err)
	input, err := dataplane.RunStage(nativetest.Stage{Worker: 1}, frame)
	require.NoError(t, err)

	require.Equal(t, [][]byte{frame}, output.Output)
	require.Empty(t, output.Drop)
	require.Empty(t, input.Output)
	require.Equal(t, [][]byte{frame}, input.Drop)
}

// Test_Dataplane_Round_ErrorReplyFailsCaller verifies that a request the
// helper refuses fails the caller, not the test, and that the helper
// answers the next request.
func Test_Dataplane_Round_ErrorReplyFailsCaller(t *testing.T) {
	var refused, next error
	test := record(t, func(t testing.TB) {
		dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultError})
		_, refused = dataplane.Round(0, 0)
		_, next = dataplane.Round(0, 0)
	})

	require.ErrorIs(t, refused, nativetest.ErrRefused)
	require.False(t, test.Failed(), test.Failures())
	require.NoError(t, next)
}

// Test_Dataplane_Round_CrashFailsTest verifies that a helper that panics
// aborts, never replying, and fails the request and the test with its end
// and its panic and stack on its error output.
func Test_Dataplane_Round_CrashFailsTest(t *testing.T) {
	var roundErr error
	test := record(t, func(t testing.TB) {
		dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultCrash})
		_, roundErr = dataplane.Round(0, 0)
	})

	failure := helperFailure(t, roundErr)
	require.NotErrorIs(t, roundErr, nativetest.ErrRefused)
	require.Equal(t, syscall.SIGABRT, signalOf(failure.State))
	require.Contains(t, failure.Stderr, "panic: injected crash")
	require.Contains(t, failure.Stderr, "goroutine ")
	require.Equal(t, syscall.SIGABRT, signalOf(test.HelperFailure(t).State))
}

// Test_Dataplane_Round_ExitLeavingProcessFailsTestAtOnce verifies that a
// helper that exits while a process it started holds its error output
// fails the request and the test at once, well within the reply timeout,
// with its end and its output: the kill reaches that process too.
func Test_Dataplane_Round_ExitLeavingProcessFailsTestAtOnce(t *testing.T) {
	var roundErr error
	var elapsed time.Duration
	test := record(t, func(t testing.TB) {
		dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultLinger})
		start := time.Now()
		_, roundErr = dataplane.Round(0, 0)
		elapsed = time.Since(start)
	})

	failure := helperFailure(t, roundErr)
	require.NotNil(t, failure.State, "the helper ended")
	require.Equal(t, 1, failure.State.ExitCode())
	require.Contains(t, failure.Stderr, "injected exit leaving a process behind")
	require.True(t, test.Failed())
	require.Less(t, elapsed, time.Second)
}

// Test_Dataplane_Round_HangFailsTestWithinTimeout verifies that a helper
// that does not answer is killed at the reply timeout and fails the
// request and the test.
func Test_Dataplane_Round_HangFailsTestWithinTimeout(t *testing.T) {
	for _, operation := range []string{"round", "benchmark"} {
		t.Run(operation, func(t *testing.T) {
			var start time.Time
			var roundErr error
			test := record(t, func(tb testing.TB) {
				dataplane := nativetest.NewDataplane(tb, nativetest.Config{Fault: helperproto.FaultHang, ReplyTimeout: faultTimeout})
				start = time.Now()
				if operation == "benchmark" {
					testing.Benchmark(func(b *testing.B) {
						dataplane.Bench(b, nil, nativetest.BenchConfig{})
					})
				} else {
					_, roundErr = dataplane.Round(0, 0)
				}
			})

			if operation == "round" {
				require.ErrorIs(t, roundErr, os.ErrDeadlineExceeded)
			}
			require.True(t, test.FailedWith(os.ErrDeadlineExceeded))
			require.Equal(t, syscall.SIGKILL, signalOf(test.HelperFailure(t).State))
			require.Less(t, time.Since(start), 2*faultTimeout)
		})
	}
}

// Test_Dataplane_Deliver_FailureFailsTest verifies that a delivery the
// helper refuses fails the next request, and the test at its end with
// how the helper ended.
func Test_Dataplane_Deliver_FailureFailsTest(t *testing.T) {
	var roundErr error
	test := record(t, func(t testing.TB) {
		dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultError})
		instance := dataplane.Instance()
		dataplane.Deliver(instance.Dp, instance.Cp.CpConfigGen.Get())
		_, roundErr = dataplane.Round(0, 0)
	})

	require.ErrorIs(t, roundErr, nativetest.ErrRefused)
	failure := test.HelperFailure(t)
	require.ErrorIs(t, failure, nativetest.ErrRefused)
	require.True(t, failure.State.Success(), "the helper quit cleanly")
}

// Test_Dataplane_Close_NonzeroExitFailsTest verifies that a helper that
// answers quit and exits nonzero fails the test.
func Test_Dataplane_Close_NonzeroExitFailsTest(t *testing.T) {
	test := record(t, func(t testing.TB) {
		nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultExit})
	})

	require.Equal(t, 3, test.HelperFailure(t).State.ExitCode())
}

// Test_Dataplane_PoolCount_RefusalLeavesHelperUsable verifies that a subtest
// receives a refused query as an error and its parent can still query the pool.
func Test_Dataplane_PoolCount_RefusalLeavesHelperUsable(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultError})
	t.Run("refused sample", func(t *testing.T) {
		_, err := dataplane.PoolCount()
		require.ErrorIs(t, err, nativetest.ErrRefused)
	})
	count, err := dataplane.PoolCount()
	require.NoError(t, err)
	require.Zero(t, count)
}

// Test_Dataplane_Close_LeakedMbufFailsTest verifies that an mbuf the
// dataplane still holds at quit fails the test.
func Test_Dataplane_Close_LeakedMbufFailsTest(t *testing.T) {
	var outstanding, poolCount uint64
	test := record(t, func(t testing.TB) {
		dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultLeak})
		result, err := dataplane.Round(0, 0)
		require.NoError(t, err)
		outstanding = result.OutstandingMbufs
		poolCount, err = dataplane.PoolCount()
		require.NoError(t, err)
	})

	require.Equal(t, uint64(1), outstanding)
	require.Equal(t, uint64(1), poolCount)
	failure := test.HelperFailure(t)
	require.ErrorIs(t, failure, nativetest.ErrRefused)
	require.Equal(t, 1, failure.State.ExitCode())
}

// Test_NewDataplane_UnknownModuleFailsTestWithLog verifies that a helper
// that cannot build its harness fails the test with its end and the
// harness's log of the cause.
func Test_NewDataplane_UnknownModuleFailsTestWithLog(t *testing.T) {
	test := record(t, func(t testing.TB) {
		nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"no-such-module"}})
	})

	failure := test.HelperFailure(t)
	require.ErrorIs(t, failure, nativetest.ErrRefused)
	require.Equal(t, 1, failure.State.ExitCode())
	require.Contains(t, failure.Stderr, "no-such-module")
	require.NotContains(t, failure.Error(), "rebuild")
}

// loaderPluginDir holds the plugin of the harness's loader test, relative
// to the module's build directory.
const loaderPluginDir = "lib/dataplane_ut/tests/loader_plugin"

// moduleBuildDir is this module's build directory, relative to this
// package's directory, where the tests run.
const moduleBuildDir = "../../../build"

// The helper's places in a module's build directory: of the module's own
// build of yanet2 and of yanet2 built as its meson subproject.
const (
	ownHelperPlace        = "tests/native/dataplane-helper"
	subprojectHelperPlace = "subprojects/yanet2/tests/native/dataplane-helper"
)

// helperKind is what a place of a module's build directory holds.
type helperKind int

const (
	// noHelper leaves the place empty.
	noHelper helperKind = iota
	// workingHelper is the helper this module's tests run.
	workingHelper
	// brokenHelper is a file that does not run.
	brokenHelper
)

// builtHelper returns the absolute path of the helper this module's tests
// run: the one the environment names or the one this module's build holds.
func builtHelper(t *testing.T) string {
	t.Helper()
	path := os.Getenv(nativetest.HelperEnv)
	if path == "" {
		path = filepath.Join(moduleBuildDir, ownHelperPlace)
	}
	path, err := filepath.Abs(path)
	require.NoError(t, err)
	return path
}

// builtLoaderPlugins returns the absolute path of the directory this
// module's build holds the plugin of the harness's loader test in.
func builtLoaderPlugins(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join(moduleBuildDir, loaderPluginDir))
	require.NoError(t, err)
	return path
}

// enterModule moves the test into a package of a new module, with no
// helper named by the environment, and returns the module's build
// directory, which holds the helpers of the kinds at their places.
//
// A working helper is a link to the one this module's tests run, so the
// paths are taken before the test leaves this package.
func enterModule(t *testing.T, helpers map[string]helperKind) string {
	t.Helper()
	working := builtHelper(t)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/consumer\n"), 0o644))
	build := filepath.Join(root, "build")
	for place, kind := range helpers {
		path := filepath.Join(build, place)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		switch kind {
		case workingHelper:
			require.NoError(t, os.Symlink(working, path))
		case brokenHelper:
			require.NoError(t, os.WriteFile(path, nil, 0o755))
		}
	}
	pkg := filepath.Join(root, "modules", "consumer")
	require.NoError(t, os.MkdirAll(pkg, 0o755))
	t.Chdir(pkg)
	t.Setenv(nativetest.HelperEnv, "")
	return build
}

// Test_NewDataplane_FindsHelper verifies that the helper the environment
// names runs first, then the one of the module's own build of yanet2, then
// the one of yanet2 built as the module's meson subproject.
func Test_NewDataplane_FindsHelper(t *testing.T) {
	cases := []struct {
		name    string
		named   bool
		helpers map[string]helperKind
	}{
		{
			name:    "named by the environment over the module's build",
			named:   true,
			helpers: map[string]helperKind{ownHelperPlace: brokenHelper},
		},
		{
			name:    "own build",
			helpers: map[string]helperKind{ownHelperPlace: workingHelper},
		},
		{
			name: "own build over the subproject build",
			helpers: map[string]helperKind{
				ownHelperPlace:        workingHelper,
				subprojectHelperPlace: brokenHelper,
			},
		},
		{
			name:    "subproject build",
			helpers: map[string]helperKind{subprojectHelperPlace: workingHelper},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			working := builtHelper(t)
			enterModule(t, tc.helpers)
			if tc.named {
				t.Setenv(nativetest.HelperEnv, working)
			}

			dataplane := nativetest.NewDataplane(t, nativetest.Config{})

			require.NotNil(t, dataplane.Instance())
		})
	}
}

// Test_NewDataplane_NoHelperInBuildFailsTest verifies that a module whose
// build directory holds the helper at none of its places fails the test
// with a missing file, naming each place.
func Test_NewDataplane_NoHelperInBuildFailsTest(t *testing.T) {
	build := enterModule(t, nil)

	test := record(t, func(t testing.TB) {
		nativetest.NewDataplane(t, nativetest.Config{})
	})

	require.True(t, test.FailedWith(fs.ErrNotExist))
	require.Contains(t, test.Failures(), filepath.Join(build, ownHelperPlace))
	require.Contains(t, test.Failures(), filepath.Join(build, subprojectHelperPlace))
}

// Test_NewDataplane_ResolvesPluginDir verifies that a relative plugin
// directory starts at the build directory of the module holding the test,
// and an absolute one is taken as given.
func Test_NewDataplane_ResolvesPluginDir(t *testing.T) {
	cases := []struct {
		name string
		// pluginDir returns the directory the test names, given the
		// absolute directory of the loader plugin.
		pluginDir func(plugins string) string
	}{
		{
			name:      "relative to the module's build directory",
			pluginDir: func(string) string { return "plugins" },
		},
		{
			name:      "absolute as given",
			pluginDir: func(plugins string) string { return plugins },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plugins := builtLoaderPlugins(t)
			build := enterModule(t, map[string]helperKind{ownHelperPlace: workingHelper})
			require.NoError(t, os.Symlink(plugins, filepath.Join(build, "plugins")))

			dataplane := nativetest.NewDataplane(t, nativetest.Config{
				ObjectTypes: []string{"loader_probe"},
				PluginDir:   tc.pluginDir(plugins),
			})

			require.Contains(
				t,
				dataplane.Instance().DataplaneObjects(),
				zone.DataplaneObject{Name: "loader_probe", PreparedSize: 24},
			)
		})
	}
}

// Test_NewDataplane_LoadsPluginObjectType verifies that the helper loads a
// type only a plugin provides, at the prepared size its constructor declares.
func Test_NewDataplane_LoadsPluginObjectType(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		ObjectTypes: []string{"loader_probe"},
		PluginDir:   loaderPluginDir,
	})

	require.Contains(
		t,
		dataplane.Instance().DataplaneObjects(),
		zone.DataplaneObject{Name: "loader_probe", PreparedSize: 24},
	)
}

// Test_NewDataplane_AssignsWorkerQueues verifies that each worker polls the
// device queue assigned to it, and every worker polls device 0 at the queue
// of its index when none is.
func Test_NewDataplane_AssignsWorkerQueues(t *testing.T) {
	cases := []struct {
		name        string
		assignments []helperproto.Assignment
		want        []zone.Assignment
	}{
		{
			name: "default queues on the first device",
			want: []zone.Assignment{
				{DeviceID: 0, QueueID: 0, Weight: 1},
				{DeviceID: 0, QueueID: 1, Weight: 1},
			},
		},
		{
			name:        "first queue of each worker's own device",
			assignments: []helperproto.Assignment{{DeviceID: 0, QueueID: 0}, {DeviceID: 1, QueueID: 0}},
			want: []zone.Assignment{
				{DeviceID: 0, QueueID: 0, Weight: 1},
				{DeviceID: 1, QueueID: 0, Weight: 1},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane := nativetest.NewDataplane(t, nativetest.Config{
				Workers:     2,
				Devices:     []string{"port0", "port1"},
				DeviceTypes: []string{"plain"},
				Assignments: tc.assignments,
			})

			workers, err := dataplane.Instance().Workers()

			require.NoError(t, err)
			require.Len(t, workers, len(tc.want))
			counters, err := dataplane.Instance().WorkerCounters()
			require.NoError(t, err)
			require.Len(t, counters, len(tc.want))
			for idx, worker := range workers {
				require.Equal(t, []zone.Assignment{tc.want[idx]}, worker.Assignments, "worker %d", idx)
				counter := counters[idx]
				require.Equal(t, idx, int(counter.WorkerIdx))
				require.Equal(t, []zone.WorkerAssignment{zone.WorkerAssignment(tc.want[idx])}, counter.Assignments)
				require.NotNil(t, counter.RxMempool)
				require.Equal(t, uint32(1024), counter.RxMempool.Capacity)
				require.Equal(t, uint32(1024), counter.RxMempool.Available)
			}
		})
	}
}

// Test_NewDataplane_PacketRecircLimitReachesDataplane verifies that the
// default and each configured redirect limit reach the shared dataplane.
func Test_NewDataplane_PacketRecircLimitReachesDataplane(t *testing.T) {
	cases := []struct {
		name       string
		configured uint16
		want       uint16
	}{
		{name: "zero selects default", configured: 0, want: 64},
		{name: "minimum limit", configured: 4, want: 4},
		{name: "nondefault limit", configured: 37, want: 37},
		{name: "maximum limit", configured: 256, want: 256},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane := nativetest.NewDataplane(t, nativetest.Config{
				PacketRecircLimit: tc.configured,
			})
			require.Equal(t, tc.want, dataplane.Instance().Dp.PacketRecircLimit)
		})
	}
}

// Test_NewDataplane_InvalidPacketRecircLimitFailsTest verifies that an
// out-of-range limit fails startup with the helper's refusal and exit code.
func Test_NewDataplane_InvalidPacketRecircLimitFailsTest(t *testing.T) {
	cases := []struct {
		name  string
		limit uint16
	}{
		{name: "below minimum", limit: 3},
		{name: "above maximum", limit: 257},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			test := record(t, func(t testing.TB) {
				nativetest.NewDataplane(t, nativetest.Config{
					PacketRecircLimit: tc.limit,
				})
			})
			failure := test.HelperFailure(t)
			require.ErrorIs(t, failure, nativetest.ErrRefused)
			require.NotNil(t, failure.State)
			require.Equal(t, 1, failure.State.ExitCode())
		})
	}
}

// Test_NewDataplane_InvalidAssignmentsFailTest verifies that the helper
// refuses assignments that do not give each worker one of the devices, and
// the test fails with its end.
func Test_NewDataplane_InvalidAssignmentsFailTest(t *testing.T) {
	cases := []struct {
		name        string
		assignments []helperproto.Assignment
	}{
		{
			name:        "device past the topology",
			assignments: []helperproto.Assignment{{DeviceID: 0, QueueID: 0}, {DeviceID: 2, QueueID: 0}},
		},
		{
			name:        "fewer assignments than workers",
			assignments: []helperproto.Assignment{{DeviceID: 0, QueueID: 0}},
		},
		{
			name: "more assignments than workers",
			assignments: []helperproto.Assignment{
				{DeviceID: 0, QueueID: 0},
				{DeviceID: 1, QueueID: 0},
				{DeviceID: 1, QueueID: 1},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			test := record(t, func(t testing.TB) {
				nativetest.NewDataplane(t, nativetest.Config{
					Workers:     2,
					Devices:     []string{"port0", "port1"},
					DeviceTypes: []string{"plain"},
					Assignments: tc.assignments,
				})
			})

			failure := test.HelperFailure(t)
			require.ErrorIs(t, failure, nativetest.ErrRefused)
			require.Equal(t, 1, failure.State.ExitCode())
		})
	}
}

// Test_Helper_RefusesIncompatibleClient verifies that a client with a missing
// or outdated version receives a refusal before the helper needs its storage.
func Test_Helper_RefusesIncompatibleClient(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
	}{
		{"missing version", 0},
		{"previous version", helperproto.Version - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := helperWithoutQuit(t, tc.version, nil)
			require.ErrorIs(t, err, nativetest.ErrRefused)
			require.ErrorIs(t, err, syscall.EPROTONOSUPPORT)
		})
	}
}

// helperWithoutQuit runs a raw client that can end its lifetime while its
// frame views are still mapped. An incompatible version is refused at startup.
func helperWithoutQuit(t *testing.T, version int, ready func(*helperproto.Mailbox, *os.File, func())) error {
	t.Helper()
	mailbox, err := helperproto.NewMailbox()
	require.NoError(t, err)
	defer mailbox.Close()
	storage, err := helperproto.NewFile("dataplane-test")
	require.NoError(t, err)
	defer storage.Close()
	require.NoError(t, storage.Truncate(12<<20))
	frames, err := helperproto.NewFile("frame-test")
	require.NoError(t, err)
	defer frames.Close()
	clientExit, clientAlive, err := os.Pipe()
	require.NoError(t, err)
	defer clientExit.Close()
	endClient := sync.OnceValue(clientAlive.Close)
	defer endClient()
	helperExit, helperAlive, err := os.Pipe()
	require.NoError(t, err)
	defer helperAlive.Close()
	defer helperExit.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, builtHelper(t))
	command.ExtraFiles = []*os.File{storage, mailbox.File(), frames, helperAlive, clientExit}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	require.NoError(t, command.Start())
	require.NoError(t, helperAlive.Close())
	wait := sync.OnceValue(command.Wait)
	defer func() {
		cancel()
		_ = wait()
	}()
	startupErr := mailbox.Call(helperproto.Start.Bind(func(writer *helperproto.Message, options *helperproto.Startup) {
		writer.Version = version
		options.Workers = 1
		options.DpMemory = 4 << 20
		options.CpMemory = 8 << 20
	}, nil), nil, faultTimeout)
	disconnect := sync.OnceFunc(func() {
		if ready != nil {
			// Only the helper holds the write end. It must still be alive
			// immediately before the client closes its lifetime pipe.
			readyFDs, err := unix.Poll([]unix.PollFd{{Fd: int32(helperExit.Fd()), Events: unix.POLLIN}}, 0)
			require.NoError(t, err)
			require.Zero(t, readyFDs)
		}
		require.NoError(t, endClient())
		var exit *exec.ExitError
		require.ErrorAs(t, wait(), &exit)
		require.Equal(t, 1, exit.ExitCode(), stderr.String())
		require.NoError(t, ctx.Err())
	})
	if ready != nil {
		require.NoError(t, startupErr)
		ready(mailbox, frames, disconnect)
	}
	disconnect()
	return startupErr
}

// Test_Helper_InvalidDeviceBeforeReservation verifies that even a surplus
// invalid ID is refused before changing the file size. Valid surplus IDs
// are ignored once the packet slots have all been assigned.
func Test_Helper_InvalidDeviceBeforeReservation(t *testing.T) {
	require.NoError(t, helperWithoutQuit(t, helperproto.Version, func(mailbox *helperproto.Mailbox, file *os.File, _ func()) {
		reserve := func(extra uint16) error {
			return mailbox.Call(helperproto.BenchReserve.Bind(func(writer *helperproto.Message, bench *helperproto.Benchmark) {
				helperproto.Put(writer, &bench.Lengths, []uint16{64})
				helperproto.Put(writer, &bench.DeviceIds, []uint16{0, extra})
			}, nil), nil, faultTimeout)
		}
		require.ErrorIs(t, reserve(65535), helperproto.ErrRefused)
		info, err := file.Stat()
		require.NoError(t, err)
		require.Zero(t, info.Size())
		require.NoError(t, reserve(0))
		require.NoError(t, mailbox.Call(helperproto.BenchRelease.Bind(nil, nil), nil, faultTimeout))
	}))
}

// reserveSeeds maps the worker's slots and fills them without preparing them.
func reserveSeeds(t *testing.T, mailbox *helperproto.Mailbox, file *os.File, seeds ...[]byte) (*helperproto.FrameMapping, int64) {
	t.Helper()
	lengths := make([]uint16, len(seeds))
	for idx, seed := range seeds {
		lengths[idx] = uint16(len(seed))
	}
	var layout *helperproto.FrameLayout
	err := mailbox.Call(helperproto.BenchReserve.Bind(func(writer *helperproto.Message, bench *helperproto.Benchmark) {
		bench.ResetPayload = true
		helperproto.Put(writer, &bench.Lengths, lengths)
	}, func(reply *helperproto.Message, plan *helperproto.FrameLocations) {
		offsets := helperproto.Get(reply, &plan.Offsets)
		require.NoError(t, reply.Err)
		var err error
		layout, err = helperproto.NewFrameLayout(offsets, lengths, plan.MarkOffset, 0)
		require.NoError(t, err)
	}), nil, faultTimeout)
	require.NoError(t, err)
	mapping, err := layout.Map(file)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mapping.Close()) })
	for idx, seed := range seeds {
		copy(mapping.Frames[idx], seed)
	}
	return mapping, layout.Size()
}

// Test_Helper_ClientLifetimeEOF verifies that a ready helper exits when the
// client drops its lifetime pipe without publishing quit.
func Test_Helper_ClientLifetimeEOF(t *testing.T) {
	require.NoError(t, helperWithoutQuit(t, helperproto.Version, func(mailbox *helperproto.Mailbox, file *os.File, disconnect func()) {
		seed := udpFrame(t)
		mapping, size := reserveSeeds(t, mailbox, file, seed)
		require.NoError(t, mailbox.Call(helperproto.BenchPrepare.Bind(nil, nil), nil, faultTimeout))
		disconnect()
		info, err := file.Stat()
		require.NoError(t, err)
		require.Equal(t, size, info.Size())
		require.Equal(t, seed, mapping.Frames[0])
	}))
}

// Test_Helper_RefusedSeedRetainsExtent verifies that only the client's
// release acknowledgement permits shrinking a partially prepared batch.
func Test_Helper_RefusedSeedRetainsExtent(t *testing.T) {
	require.NoError(t, helperWithoutQuit(t, helperproto.Version, func(mailbox *helperproto.Mailbox, file *os.File, _ func()) {
		seed := udpFrame(t)
		invalid := bytes.Clone(seed)
		invalid[14] = 0x44
		mapping, size := reserveSeeds(t, mailbox, file, seed, invalid)
		require.ErrorIs(t, mailbox.Call(helperproto.BenchPrepare.Bind(nil, nil), nil, faultTimeout), syscall.EINVAL)
		info, err := file.Stat()
		require.NoError(t, err)
		require.Equal(t, size, info.Size())
		require.Equal(t, seed, mapping.Frames[0])
		require.NoError(t, mapping.Close())
		require.NoError(t, mailbox.Call(helperproto.BenchRelease.Bind(nil, nil), nil, faultTimeout))
		info, err = file.Stat()
		require.NoError(t, err)
		require.Zero(t, info.Size())
	}))
}

// Test_StartDataplane_StdinProtocol verifies that a helper expecting options
// on stdin gets EOF and its diagnostic survives alongside the rebuild hint.
func Test_StartDataplane_StdinProtocol(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdin-helper")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nread -r options || { echo 'read options: EOF' >&2; exit 2; }\n"), 0700))
	t.Setenv(nativetest.HelperEnv, path)
	_, err := nativetest.StartDataplane(t, nativetest.Config{ReplyTimeout: faultTimeout})
	require.ErrorIs(t, err, syscall.EPROTONOSUPPORT)
	require.ErrorContains(t, err, "rebuild")
	failure := helperFailure(t, err)
	require.NotNil(t, failure.State)
	require.Equal(t, 2, failure.State.ExitCode())
	require.Contains(t, failure.Stderr, "read options: EOF")
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
}

// Test_StartDataplane_UnreadableMailbox verifies that a current helper's
// setup failure keeps its diagnostic and is not classified as a v5 peer.
func Test_StartDataplane_UnreadableMailbox(t *testing.T) {
	path := filepath.Join(t.TempDir(), "without-mailbox")
	t.Setenv("HELPER_BINARY", builtHelper(t))
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexec \"$HELPER_BINARY\" 4<&-\n"), 0700))
	t.Setenv(nativetest.HelperEnv, path)
	_, err := nativetest.StartDataplane(t, nativetest.Config{ReplyTimeout: faultTimeout})
	require.ErrorIs(t, err, io.EOF)
	require.NotErrorIs(t, err, syscall.EPROTONOSUPPORT)
	failure := helperFailure(t, err)
	require.NotEmpty(t, failure.Stderr)
	require.Equal(t, 1, failure.State.ExitCode())
}

// Test_StartDataplane_OldProtocol verifies that the incompatible helper has
// already exited when the caller receives the version error.
func Test_StartDataplane_OldProtocol(t *testing.T) {
	for _, fault := range []helperproto.Fault{helperproto.FaultOldVersion, helperproto.FaultRefuseVersion} {
		t.Run(string(fault), func(t *testing.T) {
			dataplane, err := nativetest.StartDataplane(t, nativetest.Config{Fault: fault})
			require.Nil(t, dataplane)
			require.ErrorIs(t, err, syscall.EPROTONOSUPPORT)
			require.ErrorContains(t, err, "rebuild with meson compile -C build dataplane-helper")
			failure := helperFailure(t, err)
			require.NotNil(t, failure.State)
			if fault == helperproto.FaultRefuseVersion {
				require.ErrorIs(t, err, nativetest.ErrRefused)
				require.Equal(t, 1, failure.State.ExitCode())
			} else {
				require.Equal(t, syscall.SIGKILL, signalOf(failure.State))
			}
		})
	}
}

// Test_NewDataplane_MissingHelperFailsTest verifies that a helper that is
// not built fails the test naming the build target.
func Test_NewDataplane_MissingHelperFailsTest(t *testing.T) {
	t.Setenv(nativetest.HelperEnv, filepath.Join(t.TempDir(), "dataplane-helper"))

	test := record(t, func(t testing.TB) {
		nativetest.NewDataplane(t, nativetest.Config{})
	})

	require.True(t, test.FailedWith(fs.ErrNotExist))
	require.Contains(t, test.Failures(), "meson compile -C build")
}

// Test_Dataplane_Abandon_KeepsStorageMapped verifies that an abandoned
// dataplane's helper is killed at the end of the test without failing it,
// and that its storage stays readable.
func Test_Dataplane_Abandon_KeepsStorageMapped(t *testing.T) {
	var dataplane *nativetest.Dataplane
	test := record(t, func(t testing.TB) {
		dataplane = nativetest.NewDataplane(t, nativetest.Config{Workers: 3})
		dataplane.Abandon()
	})

	require.False(t, test.Failed(), test.Failures())
	require.Equal(t, uint64(3), dataplane.Instance().Dp.WorkerCount)
	_, err := dataplane.Round(0, 0)
	require.ErrorIs(t, err, os.ErrClosed)
}

// Test_Dataplane_Abandon_CrashFailsTest verifies that an abandoned
// dataplane's helper that crashed still fails the test.
func Test_Dataplane_Abandon_CrashFailsTest(t *testing.T) {
	test := record(t, func(t testing.TB) {
		dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultCrash})
		dataplane.Abandon()
		_, err := dataplane.Round(0, 0)
		require.Error(t, err)
	})

	require.Equal(t, syscall.SIGABRT, signalOf(test.HelperFailure(t).State))
}

// Test_Dataplane_Abandon_KeptFailureFailsTest verifies that a delivery
// that failed before the dataplane was abandoned still fails the test,
// although the helper ends by the kill.
func Test_Dataplane_Abandon_KeptFailureFailsTest(t *testing.T) {
	cases := []struct {
		name  string
		fault helperproto.Fault
		// foreign delivers to a dataplane zone not the dataplane's.
		foreign bool
		// failure is the error the test fails with, when it has one.
		failure error
	}{
		{name: "refused delivery", fault: helperproto.FaultError, failure: nativetest.ErrRefused},
		{name: "timed out delivery", fault: helperproto.FaultHang, failure: os.ErrDeadlineExceeded},
		{name: "delivery to another dataplane zone", foreign: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			test := record(t, func(t testing.TB) {
				dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: tc.fault, ReplyTimeout: faultTimeout})
				instance := dataplane.Instance()
				dp := instance.Dp
				if tc.foreign {
					dp = &layout.DpConfig{}
				}
				dataplane.Deliver(dp, instance.Cp.CpConfigGen.Get())
				dataplane.Abandon()
			})

			require.True(t, test.Failed())
			if tc.failure != nil {
				require.True(t, test.FailedWith(tc.failure), test.Failures())
			}
		})
	}
}

// Test_Dataplane_Abandon_RequestInFlightEndsByKill verifies that the kill
// of an abandoned dataplane ends a request in flight with an error that
// does not fail the test.
func Test_Dataplane_Abandon_RequestInFlightEndsByKill(t *testing.T) {
	var inFlight errgroup.Group
	test := record(t, func(t testing.TB) {
		dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultHang})
		dataplane.Abandon()
		inFlight.Go(func() error {
			_, err := dataplane.Round(0, 0)
			if err == nil {
				return errors.New("the request in flight ended without an error")
			}
			return nil
		})
	})

	require.NoError(t, inFlight.Wait())
	require.False(t, test.Failed(), test.Failures())
}

// anonymousStorage counts the descriptors and mappings of anonymous
// dataplane storage this process holds.
func anonymousStorage(t testing.TB, name string) int {
	t.Helper()
	count := 0
	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	for _, entry := range entries {
		// A descriptor closed since the listing has no link left.
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err == nil && strings.Contains(target, "memfd:"+name) {
			count++
		}
	}
	maps, err := os.ReadFile("/proc/self/maps")
	require.NoError(t, err)
	return count + strings.Count(string(maps), "memfd:"+name)
}

// Test_NewDataplane_LeavesNoAnonymousStorage verifies that the storage is
// mapped while the dataplane runs and that neither a descriptor nor a
// mapping of it is left when the test ends.
func Test_NewDataplane_LeavesNoAnonymousStorage(t *testing.T) {
	before := anonymousStorage(t, nativetest.MemfdName)
	beforeTransport := anonymousStorage(t, "yanet-helper-")
	var during int
	var dataplane *nativetest.Dataplane
	test := record(t, func(t testing.TB) {
		dataplane = nativetest.NewDataplane(t, nativetest.Config{})
		during = anonymousStorage(t, nativetest.MemfdName)
		require.Greater(t, anonymousStorage(t, "yanet-helper-"), beforeTransport)
	})

	require.False(t, test.Failed(), test.Failures())
	require.Equal(t, before+1, during, "the storage is mapped once and its descriptor closed")
	require.Equal(t, before, anonymousStorage(t, nativetest.MemfdName))
	require.Equal(t, beforeTransport, anonymousStorage(t, "yanet-helper-"))
	_, err := dataplane.Round(0, 0)
	require.ErrorIs(t, err, os.ErrClosed)
	require.ErrorIs(t, dataplane.Reassign(), os.ErrClosed)
	require.Empty(t, dataplane.Marks())
}

// Test_NewDataplane_KeepsNamedStorage verifies that storage the
// environment asks to keep is a new private file in its directory, named
// in the test log and left there with the dataplane's layout.
func Test_NewDataplane_KeepsNamedStorage(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(nativetest.KeepEnv, dir)

	test := record(t, func(t testing.TB) {
		nativetest.NewDataplane(t, nativetest.Config{CPMemory: uint64(8 * datasize.MB), DPMemory: uint64(datasize.MB)})
	})

	require.False(t, test.Failed(), test.Failures())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	path := filepath.Join(dir, entries[0].Name())
	require.Contains(t, test.Logs(), path)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.Equal(t, int64(9*datasize.MB), info.Size())
	storage, err := zone.Attach(path)
	require.NoError(t, err)
	require.Len(t, storage.Instances, 1)
	require.NoError(t, storage.Close())
}
