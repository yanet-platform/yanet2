package dataplaneut_test

import (
	"bytes"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"golang.org/x/sys/unix"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
	"github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpshm"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// The addresses of the frames the rewriting tests run, and where an IPv4
// frame over Ethernet holds them.
var (
	rewritingSource      = net.IPv4(10, 0, 0, 1).To4()
	rewritingDestination = net.IPv4(10, 0, 0, 2).To4()
)

// tunnelEndpoint is the address that the tunnel packets are sent to and
// that stripTunnel decapsulates.
var tunnelEndpoint = netip.MustParseAddr("192.0.2.1")

const (
	ipv4SourceOffset      = 14 + 12
	ipv4DestinationOffset = 14 + 16
)

// rewritingCounter names the counter of the forward rule each rewriting
// test installs.
const rewritingCounter = "matched"

// newRewritingHarness returns a one-worker harness whose device port0 runs
// one forward module with the rule, which counts the packets it matches
// and passes them on.
//
// The modules that the callbacks configure over the harness's agent run
// before it, in the order given.
func newRewritingHarness(
	t *testing.T,
	rule forwardshm.ForwardRule,
	before ...func(harness *dataplaneut.Harness, agent *ffi.Agent) ffi.ChainModuleConfig,
) *dataplaneut.Harness {
	t.Helper()

	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(64 * datasize.MB),
		DPMemory:      uint64(4 * datasize.MB),
		WorkerCount:   1,
		Devices:       []string{"port0"},
		Modules:       []string{"forward", "decap", "dscp"},
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	agent, err := harness.SharedMemory().AgentAttach(
		"rewriting", 0, 16*datasize.MB,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, agent.CleanUp()) })

	backend := forward.NewBackend(harness.NativeAgent(t, agent), cpconfig.WithDelivery(harness.NativeDelivery(t)))
	handle, err := backend.Update(
		"bench",
		forward.RuleSet{Compiled: []forwardshm.ForwardRule{rule}},
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Free() })

	modules := make([]ffi.ChainModuleConfig, 0, len(before)+1)
	for _, configure := range before {
		modules = append(modules, configure(harness, agent))
	}
	modules = append(modules, ffi.ChainModuleConfig{Type: "forward", Name: "bench"})

	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: "bench",
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain:  ffi.ChainConfig{Name: "bench_chain", Modules: modules},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{
		Name:      "bench",
		Functions: []string{"bench"},
	}))
	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "bench", Weight: 1}},
	})
	return harness
}

// Test_PreparedBatch_ReturnsSlots verifies that a failed or released batch
// leaves the entire region writable, including native sanitizer guards.
func Test_PreparedBatch_ReturnsSlots(t *testing.T) {
	harness, err := dataplaneut.NewHarness(dataplaneut.Config{CPMemory: 32 << 20, DPMemory: 4 << 20, WorkerCount: 1})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	seed := rewritingPackets(t)[0].Data()
	length := uint16(len(seed))
	slots, err := harness.NewBenchSlots([]uint16{length, length}, dataplaneut.WithPayloadReset())
	require.NoError(t, err)
	offsets, size := slots.Locations()
	region, err := unix.Mmap(-1, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Munmap(region)) })
	for _, invalid := range []bool{true, false} {
		for _, offset := range offsets {
			copy(region[offset:], seed)
		}
		if invalid {
			region[offsets[1]+14] = 0x44
		}
		batch, err := slots.Prepare(region)
		if invalid {
			require.ErrorIs(t, err, syscall.EINVAL)
			require.Nil(t, batch)
		} else {
			require.NoError(t, err)
			batch.Free()
			batch.Free()
			_, err = batch.RunRewritten()
			require.ErrorIs(t, err, syscall.EINVAL)
		}
		for idx := range region {
			region[idx] = byte(idx)
		}
	}
}

// matchedPackets returns how many packets the rule of newRewritingHarness
// has matched on worker 0.
func matchedPackets(tb testing.TB, harness *dataplaneut.Harness) uint64 {
	tb.Helper()

	counters := harness.ModuleCounters(
		tb,
		dataplaneut.CounterPath{
			Device:     "port0",
			Pipeline:   "bench",
			Function:   "bench",
			Chain:      "bench_chain",
			ModuleType: "forward",
			ModuleName: "bench",
		},
		[]string{rewritingCounter},
	)
	require.Len(tb, counters, 1)
	return counters[0].Values[0][0]
}

// rewritingPackets returns two ICMP echo requests from the rewriting source
// to the rewriting destination.
func rewritingPackets(t *testing.T) []gopacket.Packet {
	t.Helper()

	packets := make([]gopacket.Packet, 0, 2)
	for seq := range uint16(2) {
		packets = append(packets, xpacket.LayersToPacket(t,
			&layers.Ethernet{
				SrcMAC:       net.HardwareAddr{0, 1, 2, 3, 4, 5},
				DstMAC:       net.HardwareAddr{0, 1, 2, 3, 4, 6},
				EthernetType: layers.EthernetTypeIPv4,
			},
			&layers.IPv4{
				Version:  4,
				TTL:      64,
				Protocol: layers.IPProtocolICMPv4,
				SrcIP:    rewritingSource,
				DstIP:    rewritingDestination,
			},
			&layers.ICMPv4{
				TypeCode: layers.CreateICMPv4TypeCode(
					layers.ICMPv4TypeEchoRequest, 0,
				),
				Seq: seq,
			},
		))
	}
	return packets
}

// Test_BenchRewriting_RewritesBeforeEachRound verifies that the callback
// runs once before each round, with an index equal to the rounds run before
// it.
func Test_BenchRewriting_RewritesBeforeEachRound(t *testing.T) {
	harness := newRewritingHarness(t, forwardshm.ForwardRule{
		Target:  "port0",
		Mode:    forwardshm.ModeNone,
		Counter: rewritingCounter,
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
	})
	packets := rewritingPackets(t)

	// The rule matches every packet, so its count tells the rounds run. A
	// call is misplaced when its index is not the number of calls before
	// it or not the number of rounds run before it.
	type tally struct{ rounds, calls, misplaced int }
	var got tally
	result := testing.Benchmark(func(b *testing.B) {
		start := matchedPackets(b, harness)
		calls := 0
		harness.BenchRewriting(b, packets, func(round int, frames [][]byte) {
			roundsRun := int(matchedPackets(b, harness)-start) / len(frames)
			if round != calls || round != roundsRun {
				got.misplaced++
			}
			calls++
		})
		got.rounds += b.N
		got.calls += calls
	})
	require.NotZero(t, result.N, "the benchmark failed")
	require.Equal(t, tally{rounds: got.rounds, calls: got.rounds}, got)
}

// Test_BenchRewriting_ModuleReadsRewrittenFrames verifies that the module
// reads every round's frames as the callback rewrote them.
func Test_BenchRewriting_ModuleReadsRewrittenFrames(t *testing.T) {
	harness := newRewritingHarness(t, forwardshm.ForwardRule{
		Target:  "port0",
		Mode:    forwardshm.ModeNone,
		Counter: rewritingCounter,
		Src4s: []xnetip.Contiguous[xnetip.Network4]{
			xnetip.MustParseContiguous4(rewritingDestination.String() + "/32"),
		},
		Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
	})
	packets := rewritingPackets(t)

	// The rule matches only the reply direction, which the callback turns
	// every frame into; swapping the addresses keeps the header checksum.
	rounds := 0
	result := testing.Benchmark(func(b *testing.B) {
		harness.BenchRewriting(b, packets, func(_ int, frames [][]byte) {
			for _, frame := range frames {
				copy(frame[ipv4SourceOffset:], rewritingDestination)
				copy(frame[ipv4DestinationOffset:], rewritingSource)
			}
		})
		rounds += b.N
	})
	require.NotZero(t, result.N, "the benchmark failed")
	require.Equal(t, rounds*len(packets), int(matchedPackets(t, harness)))
}

// stripTunnel returns the configuration of a decap module that strips the
// outer header of the packets sent to the tunnel endpoint, for
// newRewritingHarness to run before its rule.
func stripTunnel(t *testing.T) func(harness *dataplaneut.Harness, agent *ffi.Agent) ffi.ChainModuleConfig {
	t.Helper()

	return func(harness *dataplaneut.Harness, agent *ffi.Agent) ffi.ChainModuleConfig {
		decap, err := decapshm.NewConfig(
			harness.NativeAgent(t, agent),
			"strip",
			[]netip.Prefix{netip.PrefixFrom(tunnelEndpoint, 32)},
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = decapshm.FreeConfig(decap) })
		require.NoError(t, agent.UpdateModules(
			[]ffi.ModuleConfig{ffi.NewModuleConfig(unsafe.Pointer(decap))},
		))
		return ffi.ChainModuleConfig{Type: "decap", Name: "strip"}
	}
}

// markDSCP returns the configuration of a dscp module that marks every
// IPv4 packet, for newRewritingHarness to run before its rule.
func markDSCP(t *testing.T) func(harness *dataplaneut.Harness, agent *ffi.Agent) ffi.ChainModuleConfig {
	t.Helper()

	return func(harness *dataplaneut.Harness, agent *ffi.Agent) ffi.ChainModuleConfig {
		mark, err := dscpshm.NewConfig(harness.NativeAgent(t, agent), "mark", dscpshm.Config{
			DestinationPrefixes4: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
			// The highest marking flag marks every packet.
			Flag: uint8(layout.DscpMarkAlways),
			Mark: 42,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = dscpshm.FreeConfig(mark) })
		require.NoError(t, agent.UpdateModules(
			[]ffi.ModuleConfig{ffi.NewModuleConfig(unsafe.Pointer(mark))},
		))
		return ffi.ChainModuleConfig{Type: "dscp", Name: "mark"}
	}
}

// innerPacketRule returns a rule that matches only what stripTunnel leaves
// of a tunnel packet: a packet addressed to the rewriting destination.
func innerPacketRule() forwardshm.ForwardRule {
	return forwardshm.ForwardRule{
		Target:  "port0",
		Mode:    forwardshm.ModeNone,
		Counter: rewritingCounter,
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s: []xnetip.Contiguous[xnetip.Network4]{
			xnetip.MustParseContiguous4(rewritingDestination.String() + "/32"),
		},
	}
}

// tunnelPackets returns two ICMP echo requests from the rewriting source
// to the rewriting destination, each inside an IPv4 packet sent to the
// tunnel endpoint.
func tunnelPackets(t *testing.T) []gopacket.Packet {
	t.Helper()

	packets := make([]gopacket.Packet, 0, 2)
	for seq := range uint16(2) {
		packets = append(packets, xpacket.LayersToPacket(t,
			&layers.Ethernet{
				SrcMAC:       net.HardwareAddr{0, 1, 2, 3, 4, 5},
				DstMAC:       net.HardwareAddr{0, 1, 2, 3, 4, 6},
				EthernetType: layers.EthernetTypeIPv4,
			},
			&layers.IPv4{
				Version:  4,
				TTL:      64,
				Protocol: layers.IPProtocolIPv4,
				SrcIP:    net.IPv4(192, 0, 2, 2).To4(),
				DstIP:    tunnelEndpoint.AsSlice(),
			},
			&layers.IPv4{
				Version:  4,
				TTL:      64,
				Protocol: layers.IPProtocolICMPv4,
				SrcIP:    rewritingSource,
				DstIP:    rewritingDestination,
			},
			&layers.ICMPv4{
				TypeCode: layers.CreateICMPv4TypeCode(
					layers.ICMPv4TypeEchoRequest, 0,
				),
				Seq: seq,
			},
		))
	}
	return packets
}

// Test_Bench_GeometryReset_ModuleStripsHeaderEveryRound verifies that under
// the payload and geometry resets a module that strips a header gets the
// packets whole in every round.
func Test_Bench_GeometryReset_ModuleStripsHeaderEveryRound(t *testing.T) {
	harness := newRewritingHarness(t, innerPacketRule(), stripTunnel(t))
	packets := tunnelPackets(t)

	// The rule matches a packet only once its outer header is stripped,
	// which takes a whole tunnel packet, so its count tells the rounds
	// that began with whole packets.
	rounds := 0
	result := testing.Benchmark(func(b *testing.B) {
		harness.Bench(
			b, packets,
			dataplaneut.WithPayloadReset(), dataplaneut.WithGeometryReset(),
		)
		rounds += b.N
	})
	require.NotZero(t, result.N, "the benchmark failed")
	require.Equal(t, rounds*len(packets), int(matchedPackets(t, harness)))
}

// Test_BenchRewriting_GeometryReset_ReturnsFramesWhole verifies that under
// the payload and geometry resets the callback gets the frames as the
// packets were given in every round, although the module strips a header
// of each.
func Test_BenchRewriting_GeometryReset_ReturnsFramesWhole(t *testing.T) {
	harness := newRewritingHarness(t, innerPacketRule(), stripTunnel(t))
	packets := tunnelPackets(t)
	whole := xpacket.PacketsGoPayload(packets...)

	rounds, changed := 0, 0
	result := testing.Benchmark(func(b *testing.B) {
		harness.BenchRewriting(
			b, packets,
			func(_ int, frames [][]byte) {
				for idx, frame := range frames {
					if !bytes.Equal(whole[idx], frame) {
						changed++
					}
				}
			},
			dataplaneut.WithPayloadReset(), dataplaneut.WithGeometryReset(),
		)
		rounds += b.N
	})
	require.NotZero(t, result.N, "the benchmark failed")
	require.Zero(t, changed)
	require.Equal(t, rounds*len(packets), int(matchedPackets(t, harness)))
}

// Test_BenchRewriting_PayloadReset_RestoresLoopedPackets verifies that
// every round starts from the packets as given, whatever the last one did.
//
// A dscp module rewrites the payload and a forward rule redirects the
// packets into the device until their budget runs out. The callback gets
// the frames whole, each round loops the packets as often as a first lone
// round, and the rounds keep no buffer.
func Test_BenchRewriting_PayloadReset_RestoresLoopedPackets(t *testing.T) {
	harness := newRewritingHarness(t, forwardshm.ForwardRule{
		Target:  "port0",
		Mode:    forwardshm.ModeIn,
		Counter: rewritingCounter,
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
	}, markDSCP(t))
	packets := rewritingPackets(t)
	whole := xpacket.PacketsGoPayload(packets...)

	result, err := harness.HandlePackets(packets...)
	require.NoError(t, err)
	require.Len(t, result.Drop, len(packets), "the redirect budget ends every loop")
	for _, dropped := range result.Drop {
		ip := gopacket.NewPacket(dropped.RawData, layers.LayerTypeEthernet, gopacket.Default).Layer(layers.LayerTypeIPv4)
		require.NotNil(t, ip)
		require.Equal(t, uint8(42), ip.(*layers.IPv4).TOS>>2, "the dscp module rewrote the packet")
	}
	perRound := matchedPackets(t, harness)
	require.Greater(t, perRound, uint64(len(packets)), "the rule redirects every packet more than once")
	outstanding := harness.OutstandingMbufs()

	rounds, changed := 0, 0
	benchmark := testing.Benchmark(func(b *testing.B) {
		harness.BenchRewriting(
			b, packets,
			func(_ int, frames [][]byte) {
				for idx, frame := range frames {
					if !bytes.Equal(whole[idx], frame) {
						changed++
					}
				}
			},
			dataplaneut.WithPayloadReset(),
		)
		rounds += b.N
	})
	require.NotZero(t, benchmark.N, "the benchmark failed")
	require.Zero(t, changed)
	require.Equal(t, perRound*uint64(rounds+1), matchedPackets(t, harness))
	require.Equal(t, outstanding, harness.OutstandingMbufs())
}
