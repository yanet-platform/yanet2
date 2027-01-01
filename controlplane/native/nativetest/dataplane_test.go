//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"encoding/binary"
	"math"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
	"github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpshm"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm/pdumptest"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// udpFrame returns an Ethernet frame of an IPv4 UDP datagram without
// payload, which the dataplane parses.
func udpFrame(t *testing.T) []byte {
	t.Helper()
	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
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

// newDataplane starts two workers with a plain port, loads the blackhole
// module and attaches an agent.
func newDataplane(t testing.TB) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers: 2,
		Devices: []string{"port0"},
		Modules: []string{"blackhole"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "native", uint64(8*datasize.MB))
	require.NoError(t, err)
	return dataplane, owner
}

// blackholeDataplane publishes a sink and returns its input counter path.
func blackholeDataplane(t *testing.T) (*nativetest.Dataplane, zone.ModulePosition) {
	t.Helper()
	dataplane, owner := newDataplane(t)
	module, err := cpconfig.NewBlackhole(owner, "sink")
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name:    "drop",
		Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "sink"}},
	})
	return dataplane, zone.ModulePosition{
		Device: "port0", Pipeline: "input", Function: "drop", Chain: "drop",
		ModuleType: "blackhole", ModuleName: "sink",
	}
}

// Test_Dataplane_Round_DropsThroughPublishedBlackhole verifies that a
// topology Go published and the helper delivered runs in the helper's
// rounds: a blackhole on the device's input drops every frame.
func Test_Dataplane_Round_DropsThroughPublishedBlackhole(t *testing.T) {
	dataplane, _ := blackholeDataplane(t)
	frame := udpFrame(t)
	result, err := dataplane.Round(1, 0, frame, frame)

	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{frame, frame}, result.Drop)
}

// Test_Dataplane_PairedGateMiss verifies that when worker zero drops without
// a pipeline, cleanup does not reclaim the unstarted worker's input twice.
func Test_Dataplane_PairedGateMiss(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Workers: 2, ReclaimLostPackets: true})
	frame := udpFrame(t)
	_, err := dataplane.TimedRoundPair(0, [2][]byte{frame, {1}}, [2][]uint64{{1}}, [2]uint32{1, 0})
	require.ErrorIs(t, err, nativetest.ErrRefused)
	require.ErrorIs(t, err, syscall.EINVAL)

	_, err = dataplane.PausedRoundPair(
		0, [2][]byte{frame, frame}, [2][]uint64{{1}, {2, 3}}, 1,
		func() { t.Fatal("paused without reaching the gate") },
	)
	require.ErrorIs(t, err, syscall.EPROTO)
	require.ErrorContains(t, err, "worker 0 used 0 of 1")
	require.ErrorContains(t, err, "worker 1 used 0 of 2")

	result, err := dataplane.Round(1, 0, frame)
	require.NoError(t, err)
	require.Equal(t, [][]byte{frame}, result.Drop)
	require.Zero(t, result.OutstandingMbufs)
}

// The pool element includes the mbuf and is rounded to eight bytes.
const rxPayload = (int(helperproto.MbufSize)+7)&^7 - int(unsafe.Sizeof(helperproto.RteMbuf{})) - int(helperproto.MbufHeadroom)

// Test_Dataplane_Round_RXBoundaries verifies that an exact fit consumes
// all RX tailroom and a longer frame releases the entire partial round.
func Test_Dataplane_Round_RXBoundaries(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	seed := udpFrame(t)
	frame := make([]byte, rxPayload+1)
	copy(frame, seed)
	frame[rxPayload-1] = 42
	_, err := dataplane.Round(0, 0, seed, frame)
	require.ErrorIs(t, err, syscall.EMSGSIZE)
	count, err := dataplane.PoolCount()
	require.NoError(t, err)
	require.Zero(t, count)

	result, err := dataplane.Round(0, 0, seed, frame[:rxPayload])
	require.NoError(t, err)
	require.Equal(t, [][]byte{seed, frame[:rxPayload]}, result.Drop)
	require.Equal(t, uint16(rxPayload-len(seed)), result.DropDescriptors[0].Tailroom)
	require.Zero(t, result.DropDescriptors[1].Tailroom)
	require.Zero(t, result.OutstandingMbufs)
}

// Test_Dataplane_FuzzRound_SkipsOversizedFrame verifies that a fuzzed
// frame no RX mbuf holds skips its input instead of failing it, and that
// the next frame runs as before.
func Test_Dataplane_FuzzRound_SkipsOversizedFrame(t *testing.T) {
	dataplane, _ := blackholeDataplane(t)
	skipped := false
	t.Run("oversized", func(t *testing.T) {
		defer func() { skipped = t.Skipped() }()
		dataplane.FuzzRound(t, 0, 0, make([]byte, rxPayload+1))
	})
	require.True(t, skipped)

	dataplane.FuzzRound(t, 0, 0, udpFrame(t))
}

// Test_Dataplane_MeasureRounds_AdmissionRetry verifies that failed batches
// leave the helper ready for mixed standard and jumbo frames.
func Test_Dataplane_MeasureRounds_AdmissionRetry(t *testing.T) {
	dataplane, path := blackholeDataplane(t)
	seed := udpFrame(t)
	largest := math.MaxUint16&^(int(helperproto.MbufAlign)-1) - int(helperproto.MbufHeadroom)
	jumbo := make([]byte, largest+1)
	copy(jumbo, seed)
	frames := [][]byte{seed, jumbo[:largest]}
	// With the largest RX buffers even a one-byte overrun can exceed
	// the aligned length an mbuf can represent.
	if rxPayload < largest {
		frames = append(frames, jumbo[:rxPayload], jumbo[:rxPayload+1])
	}
	config := nativetest.BenchConfig{ResetPayload: true, BurstSize: 32}

	elapsed, err := dataplane.MeasureRounds(3, nil, config)
	require.NoError(t, err)
	require.Zero(t, elapsed)
	mixed := append([][]byte{seed}, slices.Repeat([][]byte{jumbo[:largest]}, 14)...)
	_, err = dataplane.MeasureRounds(0, mixed, config)
	require.NoError(t, err)
	for _, size := range []int{-1, int(helperproto.MaxBurstSize) + 1} {
		_, err = dataplane.MeasureRounds(1, frames, nativetest.BenchConfig{BurstSize: size})
		require.ErrorIs(t, err, nativetest.ErrRefused)
		require.ErrorIs(t, err, syscall.EINVAL)
	}
	_, err = dataplane.MeasureRounds(1, frames, nativetest.BenchConfig{BurstTimeStep: -time.Nanosecond})
	require.ErrorIs(t, err, nativetest.ErrRefused)
	require.ErrorIs(t, err, syscall.EINVAL)
	_, err = dataplane.MeasureRounds(1, frames, nativetest.BenchConfig{DeviceIDs: []uint16{0, 1}})
	require.ErrorIs(t, err, syscall.EINVAL)
	_, err = dataplane.MeasureRounds(1, [][]byte{seed, jumbo}, config)
	require.ErrorIs(t, err, syscall.EINVAL)
	_, err = dataplane.MeasureRounds(0, [][]byte{seed, jumbo[:largest], seed[:1], seed}, config)
	require.ErrorIs(t, err, nativetest.ErrRefused)
	require.ErrorIs(t, err, syscall.EINVAL)
	require.ErrorContains(t, err, "packet 2")
	tooMany := int(helperproto.BatchMemory)/int(helperproto.MbufSize) + 1
	_, err = dataplane.MeasureRounds(1, slices.Repeat([][]byte{seed}, tooMany), config)
	require.ErrorIs(t, err, nativetest.ErrRefused)
	require.ErrorIs(t, err, syscall.ENOMEM)

	_, err = dataplane.MeasureRounds(3, frames, config)
	require.NoError(t, err)
	var bytes int
	for _, frame := range frames {
		bytes += len(frame)
	}
	dataplane.RequireModuleCounter(t, path, "rx", uint64(3*len(frames)), uint64(3*bytes))
	workers, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(3), workers[0].Iterations)
}

// Test_Dataplane_MeasureRounds_SeparateBudget verifies that a batch larger
// than the worker pool dispatches every packet with worker allocations closed.
func Test_Dataplane_MeasureRounds_SeparateBudget(t *testing.T) {
	dataplane, path := blackholeDataplane(t)
	seed := udpFrame(t)
	require.NoError(t, dataplane.SetAllocationBudget(0))
	_, err := dataplane.Round(0, 0, seed)
	require.ErrorIs(t, err, syscall.ENOMEM)
	const rounds, size = 2, 4096
	frames := slices.Repeat([][]byte{seed}, size)
	_, err = dataplane.MeasureRounds(rounds, frames, nativetest.BenchConfig{})
	require.NoError(t, err)
	workers, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(rounds), workers[0].Iterations)
	count, err := dataplane.PoolCount()
	require.NoError(t, err)
	require.Zero(t, count)
	_, err = dataplane.Round(0, 0, seed)
	require.ErrorIs(t, err, syscall.ENOMEM)
	dataplane.RequireModuleCounter(t, path, "rx", rounds*size, uint64(rounds*size*len(seed)))
	require.NoError(t, dataplane.SetAllocationBudget(-1))
	result, err := dataplane.Round(0, 0, seed)
	require.NoError(t, err)
	require.Zero(t, result.OutstandingMbufs)
}

// Test_Dataplane_MeasureRounds_Bursts verifies that the worker accounts
// for the longer frames in later bursts on every pass.
func Test_Dataplane_MeasureRounds_Bursts(t *testing.T) {
	dataplane, path := blackholeDataplane(t)
	require.NoError(t, dataplane.SetAllocationBudget(0))
	const rounds, size, burstSize = 2, 8192, 32
	const bursts = size / burstSize
	seed := udpFrame(t)
	padded := append(seed, make([]byte, bursts-1)...)
	frames := make([][]byte, size)
	for idx := range frames {
		frames[idx] = padded[:len(seed)+idx/burstSize]
	}
	_, err := dataplane.MeasureRounds(rounds, frames, nativetest.BenchConfig{BurstSize: burstSize})
	require.NoError(t, err)
	workers, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(rounds*bursts), workers[0].Iterations)
	require.Zero(t, workers[1].Iterations)
	const paddingPerRound = burstSize * bursts * (bursts - 1) / 2
	bytesPerRound := size*len(seed) + paddingPerRound
	dataplane.RequireModuleCounter(t, path, "rx", rounds*size, uint64(rounds*bytesPerRound))
}

// twoPortSink connects two ports to the same blackhole pipeline.
func twoPortSink(t *testing.T, workers int) *nativetest.Dataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers: workers,
		Devices: []string{"port0", "port1"},
		Modules: []string{"blackhole"},
	})
	owner := dataplane.AttachAgent(t, "native", uint64(8*datasize.MB))
	module, err := cpconfig.NewBlackhole(owner, "sink")
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name:    "drop",
		Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "sink"}},
	})
	dataplane.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name:  "port1",
		Input: []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
	})

	return dataplane
}

// Test_Dataplane_MeasureRounds_DeviceOrder verifies that each replay keeps
// frames on their ingress devices, including the last partial burst.
func Test_Dataplane_MeasureRounds_DeviceOrder(t *testing.T) {
	dataplane := twoPortSink(t, 1)
	// Distinct powers of two identify the frames in each byte counter.
	seed := udpFrame(t)
	frames := make([][]byte, 5)
	for idx := range frames {
		frames[idx] = append(slices.Clone(seed), make([]byte, 1<<idx)...)
	}
	const rounds = 3
	_, err := dataplane.MeasureRounds(rounds, frames, nativetest.BenchConfig{
		DeviceIDs: []uint16{0, 1, 1, 0, 1},
		BurstSize: 2,
	})
	require.NoError(t, err)
	path := zone.ModulePosition{
		Device: "port0", Pipeline: "input", Function: "drop", Chain: "drop",
		ModuleType: "blackhole", ModuleName: "sink",
	}
	dataplane.RequireModuleCounter(t, path, "rx", rounds*2, uint64(rounds*(2*len(seed)+1+8)))
	path.Device = "port1"
	dataplane.RequireModuleCounter(t, path, "rx", rounds*3, uint64(rounds*(3*len(seed)+2+4+16)))
	workers, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(rounds*3), workers[0].Iterations)
}

// Test_Dataplane_ProfileRounds_ModuleTypes verifies that calls from multiple
// instances accumulate by type and include each final partial burst.
func Test_Dataplane_ProfileRounds_ModuleTypes(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices: []string{"port0"},
		Modules: []string{"blackhole", "dscp", "forward"},
	})
	owner := dataplane.AttachAgent(t, "native", uint64(8*datasize.MB))
	first, err := dscpshm.NewConfig(owner, "first", dscpshm.Config{})
	require.NoError(t, err)
	second, err := dscpshm.NewConfig(owner, "second", dscpshm.Config{})
	require.NoError(t, err)
	sink, err := cpconfig.NewBlackhole(owner, "sink")
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{first, second, sink}, owner, cpconfig.ChainConfig{
		Name: "mark",
		Modules: []cpconfig.ChainModuleConfig{
			{Type: "dscp", Name: "first"}, {Type: "dscp", Name: "second"},
			{Type: "blackhole", Name: "sink"},
		},
	})

	frames := slices.Repeat([][]byte{udpFrame(t)}, 5)
	profile, err := dataplane.ProfileRounds(3, frames, nativetest.BenchConfig{BurstSize: 2})
	require.NoError(t, err)
	require.Len(t, profile.Modules, 2)
	mark := profile.Modules["dscp"]
	drop := profile.Modules["blackhole"]
	require.Equal(t, uint64(18), mark.Calls)
	require.Equal(t, uint64(30), mark.Packets)
	require.Equal(t, uint64(9), drop.Calls)
	require.Equal(t, uint64(15), drop.Packets)
	require.Positive(t, mark.Elapsed)
	require.Positive(t, drop.Elapsed)
	require.Positive(t, profile.Input)
	require.Positive(t, profile.Collect)
	require.Positive(t, profile.Restore)
	require.GreaterOrEqual(t, profile.Pipeline, mark.Elapsed+drop.Elapsed)
	require.GreaterOrEqual(t, profile.Elapsed, profile.Input+profile.Pipeline+profile.Collect+profile.Restore)
}

// Test_Dataplane_ProfileRounds_Retry verifies that a failed replay releases
// the batch and leaves no samples in the next profile.
func Test_Dataplane_ProfileRounds_Retry(t *testing.T) {
	dataplane, _ := blackholeDataplane(t)
	frames := [][]byte{udpFrame(t)}
	require.NoError(t, dataplane.SetTime(time.Unix(0, 1)))
	_, err := dataplane.ProfileRounds(3, frames, nativetest.BenchConfig{BurstTimeStep: math.MaxInt64})
	require.ErrorIs(t, err, syscall.EOVERFLOW)
	_, err = dataplane.MeasureRounds(1, frames, nativetest.BenchConfig{})
	require.NoError(t, err)
	profile, err := dataplane.ProfileRounds(1, frames, nativetest.BenchConfig{})
	require.NoError(t, err)
	require.Equal(t, uint64(1), profile.Modules["blackhole"].Calls)
	require.Equal(t, uint64(1), profile.Modules["blackhole"].Packets)
}

// decapDataplane strips an IPv6 tunnel and exposes the module counters.
func decapDataplane(t *testing.T, workers int) (*nativetest.Dataplane, zone.ModulePosition) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers: workers,
		Devices: []string{"port0"},
		Modules: []string{"decap"},
	})
	owner := dataplane.AttachAgent(t, "native", uint64(8*datasize.MB))
	module, err := decapshm.NewConfig(owner, "tunnel", []netip.Prefix{netip.MustParsePrefix("2001:db8::2/128")})
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name: "strip", Modules: []cpconfig.ChainModuleConfig{{Type: "decap", Name: "tunnel"}},
	})
	return dataplane, zone.ModulePosition{
		Device: "port0", Pipeline: "input", Function: "strip", Chain: "strip",
		ModuleType: "decap", ModuleName: "tunnel",
	}
}

// Test_Dataplane_MeasureRounds_GeometryRetry verifies that dispatch stops
// at the first burst that changes geometry and a retry includes the tail.
func Test_Dataplane_MeasureRounds_GeometryRetry(t *testing.T) {
	dataplane, path := decapDataplane(t, 1)
	plain := udpFrame(t)
	tunnel := ipv6Frame(t, layers.IPProtocolIPv4, gopacket.Payload(plain[14:]))
	frames := [][]byte{plain, plain, tunnel, tunnel, tunnel}
	config := nativetest.BenchConfig{BurstSize: 2, ResetPayload: true}
	_, err := dataplane.MeasureRounds(3, frames, config)
	require.ErrorIs(t, err, syscall.EINVAL)
	dataplane.RequireModuleCounter(t, path, "rx", 4, uint64(2*len(plain)+2*len(tunnel)))

	config.ResetGeometry = true
	_, err = dataplane.MeasureRounds(3, frames, config)
	require.NoError(t, err)
	workers, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(2+3*3), workers[0].Iterations)
	const plainCount, tunnelCount = 2 + 3*2, 2 + 3*3
	const total = plainCount + tunnelCount
	dataplane.RequireModuleCounter(t, path, "rx", total, uint64(plainCount*len(plain)+tunnelCount*len(tunnel)))
	dataplane.RequireModuleCounter(t, path, "tx", total, uint64(total*len(plain)))
}

// Test_Dataplane_MeasureRounds_TimeOverflow verifies that an overflowing
// step skips dispatch and a retry continues from the last successful step.
func Test_Dataplane_MeasureRounds_TimeOverflow(t *testing.T) {
	dataplane, _ := blackholeDataplane(t)
	frames := [][]byte{udpFrame(t)}
	require.NoError(t, dataplane.SetTime(time.Unix(0, 1)))

	_, err := dataplane.MeasureRounds(3, frames, nativetest.BenchConfig{BurstTimeStep: math.MaxInt64})
	require.ErrorIs(t, err, syscall.EOVERFLOW)
	_, err = dataplane.MeasureRounds(1, frames, nativetest.BenchConfig{})
	require.NoError(t, err)
	now, ok := dataplane.Instance().CurrentTime()
	require.True(t, ok)
	require.Equal(t, uint64(math.MaxUint64), now)
	workers, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(3), workers[0].Iterations)
}

// Test_Dataplane_BenchRewriting_BurstTime verifies that each burst sees
// one clock step from the callback's time, continuing across passes.
func Test_Dataplane_BenchRewriting_BurstTime(t *testing.T) {
	capture := pdumptest.NewCapture(t, nativetest.Config{})
	ring := capture.NewRing("capture-ring", 4096, ringshm.DefaultPublishBatch)
	capture.Link("capture-ring", 64)
	readers, err := ring.OpenReaders()
	require.NoError(t, err)
	packets := slices.Repeat([]gopacket.Packet{xpacket.ParseEtherPacket(udpFrame(t))}, 5)
	const start = 12345
	const step = 7 * time.Nanosecond
	var completed bool
	testing.Benchmark(func(b *testing.B) {
		// Limit the capture to two passes, independent of calibration.
		b.N = 2
		capture.BenchRewriting(b, packets, func(round int, _ [][]byte) {
			if round == 0 {
				require.NoError(b, capture.SetTime(time.Unix(0, start)))
			}
		}, nativetest.BenchConfig{BurstSize: 2, BurstTimeStep: step})
		completed = !b.Failed()
		b.SkipNow()
	})
	require.True(t, completed)

	records := readers[0].Read(4096)
	ticks := []uint64{1, 1, 2, 2, 3, 4, 4, 5, 5, 6}
	require.Len(t, records, len(ticks))
	for idx, record := range records {
		var header layout.PdumpRecordHdr
		_, err := binary.Decode(record.Bytes, binary.LittleEndian, &header)
		require.NoError(t, err)
		require.Equal(t, start+ticks[idx]*uint64(step), header.Timestamp, "packet %d", idx)
	}
	now, ok := capture.Instance().CurrentTime()
	require.True(t, ok)
	require.Equal(t, start+6*uint64(step), now)
}

// Test_Dataplane_BenchRewriting_RXLayout verifies that a short final burst
// leaves cached slots behind and the ring restarts at each page boundary.
func Test_Dataplane_BenchRewriting_RXLayout(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	const refill = int(helperproto.RxCache + helperproto.RxBurst)
	const tail = 3
	seed := xpacket.ParseEtherPacket(udpFrame(t))
	packets := slices.Repeat([]gopacket.Packet{seed}, refill+tail)
	var addresses []uintptr
	testing.Benchmark(func(b *testing.B) {
		dataplane.BenchRewriting(b, packets, func(_ int, frames [][]byte) {
			for _, frame := range frames {
				addresses = append(addresses, uintptr(unsafe.Pointer(&frame[0])))
			}
			// Inspect the reservation without dispatching a large round.
			b.SkipNow()
		}, nativetest.BenchConfig{})
	})
	require.Len(t, addresses, len(packets))

	const page = 2 << 20
	first := addresses[refill-1]
	prefix := uintptr(helperproto.RxHeader+helperproto.MbufHeadroom) + unsafe.Sizeof(helperproto.RteMbuf{})
	require.Equal(t, prefix, first%page)
	require.Greater(t, addresses[refill-2], first)
	stride := addresses[refill-2] - first
	require.Greater(t, stride, uintptr(helperproto.MbufSize))
	require.Less(t, stride, uintptr(page))
	perPage := page / stride
	address := func(slot uintptr) uintptr {
		return first + slot/perPage*page + slot%perPage*stride
	}
	for idx := range refill {
		require.Equal(t, address(uintptr(refill-1-idx)), addresses[idx], "packet %d", idx)
	}
	for idx := range tail {
		slot := refill + int(helperproto.RxCache) + tail - 1 - idx
		require.Equal(t, address(uintptr(slot)), addresses[refill+idx], "tail %d", idx)
	}
}

// Test_Dataplane_BenchRewriting_NestedRequests verifies that callbacks
// see the previous callback's edits with payload reset, or the worker's
// edits without it, even when nested requests overwrite scratch.
func Test_Dataplane_BenchRewriting_NestedRequests(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices: []string{"port0", "port1"}, Modules: []string{"dscp"},
	})
	owner := dataplane.AttachAgent(t, "native", uint64(8*datasize.MB))
	const mark = 46
	module, err := dscpshm.NewConfig(owner, "mark", dscpshm.Config{
		Flag: uint8(layout.DscpMarkAlways), Mark: mark,
		DestinationPrefixes4: []netip.Prefix{netip.MustParsePrefix("198.51.100.1/32")},
	})
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name: "rewrite", Modules: []cpconfig.ChainModuleConfig{{Type: "dscp", Name: "mark"}},
	})
	dataplane.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name: "port1", Input: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	require.NoError(t, dataplane.SetTime(time.Unix(0, 12345)))
	seed := udpFrame(t)
	secondSeed := append(slices.Clone(seed), 1)
	packets := []gopacket.Packet{xpacket.ParseEtherPacket(seed), xpacket.ParseEtherPacket(secondSeed)}
	var calls, expected int
	var expectedIterations int
	run := func(b *testing.B, reset bool) {
		expected += b.N
		expectedIterations += 2*b.N + 1 // Two bursts per pass and one nested round.
		config := nativetest.BenchConfig{DeviceIDs: []uint16{1}, ResetPayload: reset, BurstSize: 1}
		dataplane.BenchRewriting(b, packets, func(round int, frames [][]byte) {
			calls++
			if round == 0 {
				b.StopTimer()
				first := uintptr(unsafe.Pointer(&frames[0][0]))
				second := uintptr(unsafe.Pointer(&frames[1][0]))
				require.NotEqual(b, first%4096, second%4096)
				require.Equal(b, seed, frames[0])
				require.Equal(b, secondSeed, frames[1])
				_, err := dataplane.MeasureRounds(1, frames, config)
				require.Error(b, err)
				nested, err := dataplane.Round(0, 1, frames...)
				require.NoError(b, err)
				require.Zero(b, nested.OutstandingMbufs)
				config.DeviceIDs[0] = 0
			} else {
				previous := byte(round) & 3
				require.Equal(b, previous, frames[0][15])
				if !reset {
					previous |= mark << 2
				}
				require.Equal(b, previous, frames[1][15])
			}
			ecn := byte(round+1) & 3
			frames[0][15], frames[1][15] = ecn, ecn
		}, config)
	}
	result := testing.Benchmark(func(b *testing.B) {
		run(b, false)
		run(b, true)
	})
	require.Positive(t, result.N)
	require.Equal(t, expected, calls)
	workers, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(expectedIterations), workers[0].Iterations)
	dataplane.RequireModuleCounter(t, zone.ModulePosition{
		Device: "port0", Pipeline: "input", Function: "rewrite", Chain: "rewrite",
		ModuleType: "dscp", ModuleName: "mark",
	}, "rx", uint64(calls), uint64(calls*len(secondSeed)))
	now, ok := dataplane.Instance().CurrentTime()
	require.True(t, ok)
	require.Equal(t, uint64(12345), now)
}

// serializeFrame returns the bytes of the layers with their lengths fixed,
// a raw payload kept as given however malformed.
func serializeFrame(t *testing.T, frame ...gopacket.SerializableLayer) []byte {
	t.Helper()
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, frame...))
	return buffer.Bytes()
}

// ipv6Frame returns an Ethernet frame of an IPv6 header of the next header
// followed by the payload.
func ipv6Frame(t *testing.T, next layers.IPProtocol, payload ...gopacket.SerializableLayer) []byte {
	t.Helper()
	return serializeFrame(t, append([]gopacket.SerializableLayer{
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
			DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
			EthernetType: layers.EthernetTypeIPv6,
		},
		&layers.IPv6{
			Version:    6,
			HopLimit:   64,
			NextHeader: next,
			SrcIP:      net.ParseIP("2001:db8::1"),
			DstIP:      net.ParseIP("2001:db8::2"),
		},
	}, payload...)...)
}

// ipv6ExtensionChainFrame returns an Ethernet frame of an IPv6 header
// whose payload of the length given is a Hop-by-Hop extension chain laid
// out as the parser walks it.
//
// The first stub, a next header and an extension length, sits at the
// payload start and every next one (1 + extension length) * 8 bytes after
// the one before; the bytes between stubs stay zero, which the walk never
// reads.
func ipv6ExtensionChainFrame(t *testing.T, payloadLength int, stubs [][2]byte) []byte {
	t.Helper()
	chain := make([]byte, payloadLength)
	offset := 0
	for _, stub := range stubs {
		require.Less(t, offset+1, len(chain), "each stub fits the payload: the walk reads it before advancing")
		copy(chain[offset:], stub[:])
		offset += (1 + int(stub[1])) * 8
	}
	return ipv6Frame(t, layers.IPProtocolIPv6HopByHop, gopacket.Payload(chain))
}

// Test_Dataplane_ParseFrames_IPv6ExtensionChains verifies that the parser
// walks a Hop-by-Hop chain within the payload the frame declares: a chain
// ending exactly there parses, while one advancing past it, or past 65535
// bytes, where a wrapping cursor would walk the chain again, is refused.
func Test_Dataplane_ParseFrames_IPv6ExtensionChains(t *testing.T) {
	hopByHop := byte(layers.IPProtocolIPv6HopByHop)
	// The 32 stubs of 2048 bytes each take the cursor past 65535 inside
	// the largest frame a packet's buffer holds: with the headroom before
	// it, the buffer is 65535 bytes long. The Ethernet and IPv6 headers take
	// 54 bytes of the frame.
	largest := math.MaxUint16 - int(helperproto.MbufHeadroom) - 54
	wrapping := make([][2]byte, 32)
	for idx := range wrapping {
		wrapping[idx] = [2]byte{hopByHop, 255}
	}
	cases := []struct {
		name     string
		frame    []byte
		accepted bool
	}{
		{
			name:     "short chain ending at the declared payload",
			frame:    ipv6ExtensionChainFrame(t, 16, [][2]byte{{hopByHop, 0}, {byte(layers.IPProtocolNoNextHeader), 0}}),
			accepted: true,
		},
		{
			name:  "advance past the declared payload",
			frame: ipv6ExtensionChainFrame(t, 16, [][2]byte{{hopByHop, 255}}),
		},
		{
			name:  "advances summing past 65535 bytes",
			frame: ipv6ExtensionChainFrame(t, largest, wrapping),
		},
	}
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			verdicts, err := dataplane.ParseFrames(tc.frame)

			require.NoError(t, err)
			require.Equal(t, []bool{tc.accepted}, verdicts)
		})
	}
}

// Test_Dataplane_SegmentedRound_RefusesWholeBatch verifies that even a
// chain with complete headers prevents a worker iteration. The next valid
// round reaches the published sink exactly once.
func Test_Dataplane_SegmentedRound_RefusesWholeBatch(t *testing.T) {
	frame := udpFrame(t)
	valid := [][]byte{frame}
	chain := [][]byte{frame, {1}}
	for _, api := range []struct {
		name string
		run  func(*nativetest.Dataplane, ...[][]byte) (*nativetest.RoundResult, error)
	}{
		{"ordinary", func(dataplane *nativetest.Dataplane, frames ...[][]byte) (*nativetest.RoundResult, error) {
			return dataplane.SegmentedRound(0, 0, frames...)
		}},
		{"limited headroom", func(dataplane *nativetest.Dataplane, frames ...[][]byte) (*nativetest.RoundResult, error) {
			return dataplane.SegmentedRoundWithHeadroom(0, 0, []uint16{0}, frames...)
		}},
		{"extra tailroom", func(dataplane *nativetest.Dataplane, frames ...[][]byte) (*nativetest.RoundResult, error) {
			return dataplane.SegmentedRoundWithTailroom(0, 0, []uint16{20}, frames...)
		}},
	} {
		for _, tc := range []struct {
			name   string
			frames [][][]byte
			packet string
		}{
			{"no segments", [][][]byte{nil}, "packet 0"},
			{"chained payload", [][][]byte{chain}, "packet 0"},
			{"chain between valid frames", [][][]byte{valid, chain, valid}, "packet 1"},
		} {
			t.Run(api.name+"/"+tc.name, func(t *testing.T) {
				dataplane, path := blackholeDataplane(t)
				result, err := api.run(dataplane, tc.frames...)
				require.ErrorIs(t, err, nativetest.ErrRefused)
				require.ErrorIs(t, err, syscall.EINVAL)
				require.ErrorContains(t, err, tc.packet)
				require.Nil(t, result)
				workers, err := dataplane.Instance().WorkerCounters()
				require.NoError(t, err)
				require.Zero(t, workers[0].Iterations)
				dataplane.RequireModuleCounter(t, path, "rx", 0, 0)

				result, err = api.run(dataplane, valid)
				require.NoError(t, err)
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{frame}, result.Drop)
				require.Zero(t, result.OutstandingMbufs)
				dataplane.RequireModuleCounter(t, path, "rx", 1, uint64(len(frame)))
			})
		}
	}
}

// Test_Dataplane_SegmentedRound_NonInitialFragmentParses verifies that a
// contiguous IPv6 fragment needs no complete TCP header.
func Test_Dataplane_SegmentedRound_NonInitialFragmentParses(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	frame := ipv6Frame(t, layers.IPProtocolIPv6Fragment,
		&layers.IPv6Fragment{NextHeader: layers.IPProtocolTCP, FragmentOffset: 1},
		gopacket.Payload(make([]byte, 8)),
	)
	require.Len(t, frame, 70)

	result, err := dataplane.SegmentedRound(0, 0, [][]byte{frame})

	require.NoError(t, err)
	require.Equal(t, [][]byte{frame}, result.Drop)
}

// Test_Dataplane_SegmentedRound_IPv6ShortExtensionChainCarriesLastNextHeader
// verifies that a Hop-by-Hop chain ending exactly at the declared payload
// length parses with its last next header as the transport type.
func Test_Dataplane_SegmentedRound_IPv6ShortExtensionChainCarriesLastNextHeader(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	noNextHeader := layers.IPProtocolNoNextHeader
	frame := ipv6ExtensionChainFrame(t, 16, [][2]byte{
		{byte(layers.IPProtocolIPv6HopByHop), 0},
		{byte(noNextHeader), 0},
	})

	result, err := dataplane.SegmentedRound(0, 0, [][]byte{frame})

	require.NoError(t, err)
	require.Len(t, result.DropDescriptors, 1)
	require.Equal(t, uint16(noNextHeader), result.DropDescriptors[0].TransportType)
}
