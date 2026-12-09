//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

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
	// the largest frame a packet's buffer holds.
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
			frame: ipv6ExtensionChainFrame(t, 65162, wrapping),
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

// Test_Dataplane_SegmentedRound_IPv6ExtensionChainCrossingSegmentIsRefused
// verifies that a Hop-by-Hop chain advancing past the first segment is
// refused instead of reading header bytes beyond it: the walk follows
// pointers into the first segment alone.
func Test_Dataplane_SegmentedRound_IPv6ExtensionChainCrossingSegmentIsRefused(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	// One stub, 256 bytes on.
	frame := ipv6ExtensionChainFrame(t, 300, [][2]byte{{byte(layers.IPProtocolIPv6HopByHop), 31}})
	require.Len(t, frame, 354)

	result, err := dataplane.SegmentedRound(0, 0, [][]byte{frame[:200], frame[200:]})

	require.ErrorIs(t, err, nativetest.ErrRefused)
	require.Nil(t, result)
}

// Test_Dataplane_SegmentedRound_NonInitialFragmentAcrossSegmentsParses
// verifies that a non-initial fragment whose transport header region
// crosses a segment boundary parses: the parser reads no payload as ports,
// which the sanitized suite reports as a read past the first segment.
func Test_Dataplane_SegmentedRound_NonInitialFragmentAcrossSegmentsParses(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	frame := ipv6Frame(t, layers.IPProtocolIPv6Fragment,
		&layers.IPv6Fragment{NextHeader: layers.IPProtocolTCP, FragmentOffset: 1},
		gopacket.Payload(make([]byte, 8)),
	)
	require.Len(t, frame, 70)

	result, err := dataplane.SegmentedRound(0, 0, [][]byte{frame[:64], frame[64:]})

	require.NoError(t, err)
	require.Equal(t, [][]byte{frame[:64]}, result.Drop)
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

// loaderPluginDir holds the plugin of the harness's loader test, relative
// to the module's build directory.
const loaderPluginDir = "lib/dataplane_ut/tests/loader_plugin"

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
