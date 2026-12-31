// Package pipeline_test holds regression tests for the dataplane pipeline
// dispatch logic implemented in lib/dataplane/pipeline/pipeline.c.
//
// The tests here lock in the correctness rules of the single-chain fast path
// and of its device-entry counterpart:
//
//  1. A function whose chains are all zero-weight must DROP all packets
//     rather than route them to a disabled chain.
//
//  2. Two single-chain functions chained in one pipeline hand packets from the
//     first to the second intact and drop exactly what the chain drops.
//
//  3. A device entry whose pipelines are all zero-weight must DROP all packets
//     rather than route them to a disabled pipeline.
//
//  4. The single-pipeline fast path delivers the whole batch to the one bound
//     pipeline intact.
//
//  5. A function or a device entry of several children lists each packet on
//     the child its hash selects, and the child runs on a front of its own
//     holding exactly those packets.
//
//  6. A function finds no drop of an earlier function on its front, also when
//     the first function runs on the front of the device entry itself.
//
//  7. The worker counts every dropped packet once, whether a chain, a
//     zero-weight function or a zero-weight device entry drops it.
//
//  8. The packets a function lets through pass the later functions in order,
//     also when it drops others of their batch.
package pipeline_test

import (
	"fmt"
	"math"
	"net"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/forward/tests/forwardtest"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm/pdumptest"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// Memory sizes for the dispatch regression harness.
//
// They are generous because a single test compiles two ACL modules in one
// agent arena.
const (
	dispatchCPSize  = 32 * datasize.MB
	dispatchDPSize  = 16 * datasize.MB
	dispatchMemSize = 16 * datasize.MB
)

// dispatchUDPPacket builds a single Ethernet/IPv4/UDP packet whose source and
// destination addresses fall in the ranges used by the test rules.
func dispatchUDPPacket(t *testing.T) gopacket.Packet {
	t.Helper()

	return dispatchUDPPacketFrom(t, 12345)
}

// dispatchUDPPacketFrom builds the packet of dispatchUDPPacket with the
// source port given, which tells packets of one batch apart.
func dispatchUDPPacketFrom(t *testing.T, source layers.UDPPort) gopacket.Packet {
	t.Helper()

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}
	udp := layers.UDP{SrcPort: source, DstPort: 80}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip4))
	return xpacket.LayersToPacket(t, &eth, &ip4, &udp)
}

// setupACLBackend creates a single-device harness with the acl module loaded
// and returns it together with an attached agent and ACL backend.
func setupACLBackend(
	t *testing.T,
	agentName string,
	extraModules ...string,
) (*nativetest.Dataplane, *agent.Agent, acl.Backend) {
	t.Helper()

	modules := append([]string{"acl"}, extraModules...)
	cfg := nativetest.Config{
		CPMemory: uint64(dispatchCPSize),
		DPMemory: uint64(dispatchDPSize),
		Workers:  1,
		Devices:  []string{"port0"},
		Modules:  modules,
	}
	h := nativetest.NewDataplane(t, cfg)
	agent := h.AttachAgent(t, agentName, uint64(dispatchMemSize))

	backend := acl.NewBackend(agent, cpconfig.WithDelivery(h.Deliver))
	return h, agent, backend
}

// publishMatchAllACL creates an ACL module whose single rule matches every
// IPv4 UDP packet with the given action and publishes it to shared memory.
func publishMatchAllACL(t *testing.T, harness *nativetest.Dataplane, backend acl.Backend, name string, action uint32) {
	t.Helper()

	rule := aclshm.ACLRule{
		Kind:        aclshm.RuleKindL3,
		Actions:     []aclshm.ACLAction{{Kind: action}},
		Devices:     filter.Devices{{Name: "port0"}},
		Src4s:       []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:       []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:       []xnetip.BiContiguous{},
		Dst6s:       []xnetip.BiContiguous{},
		ProtoRanges: filter.ProtoRanges{{From: 17, To: 17}},
		Fragment:    filter.FragmentAny,
	}
	handle, err := backend.NewModule(name, []aclshm.ACLRule{rule}, "", "")
	require.NoError(t, err)
	harness.RetainConfig(handle.Free)
	require.NoError(t, backend.UpdateModule(handle))
}

// TestZeroWeightFunctionDropsAllPackets verifies that a function whose only
// chain has weight 0 drops every packet instead of running its disabled chain.
//
// The input terminal also drops packets that pass the ACL, so an empty output
// does not prove the rule. The receive counter of the ACL shows that the
// disabled chain saw no packet.
func TestZeroWeightFunctionDropsAllPackets(t *testing.T) {
	const configName = "zw-acl"

	h, agent, backend := setupACLBackend(t, "zw-test")
	publishMatchAllACL(t, h, backend, configName, aclshm.ActionAllow)

	// Register an ACL function whose single chain has weight 0, which the
	// dataplane treats as fully disabled.
	require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
		Name: configName,
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 0,
			Chain: cpconfig.ChainConfig{
				Name:    configName + "_chain",
				Modules: []cpconfig.ChainModuleConfig{{Type: "acl", Name: configName}},
			},
		}},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name:      configName,
		Functions: []string{configName},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "dummy"}))
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})

	const packetCount = 4
	pkts := make([]gopacket.Packet, packetCount)
	for idx := range packetCount {
		pkts[idx] = dispatchUDPPacket(t)
	}

	result, err := h.HandlePackets(pkts...)
	require.NoError(t, err)
	require.Empty(t, result.Output,
		"zero-weight function must not forward any packet to output")
	require.Len(t, result.Drop, packetCount,
		"zero-weight function must drop all packets")
	requireDisposed(t, h, packetCount)
	require.Zero(t, moduleCounterPackets(t, h, configName, configName, configName+"_chain", "acl", configName, "rx"))
}

// TestSequentialSingleChainFunctions verifies that two single-chain functions
// chained in one pipeline route packets correctly through the single-chain
// fast path.
//
// The pipeline runs funcA (ACL allow-all) followed by funcB (ACL deny-all),
// both single-chain functions. funcA forwards all N packets to funcB, which
// drops every one, so the egress output is empty. funcB's input counter must
// equal N, confirming the fast path handed funcA's output to funcB intact
// rather than losing or smuggling packets.
func TestSequentialSingleChainFunctions(t *testing.T) {
	const (
		aclA       = "allow-all"
		aclB       = "deny-all"
		pipelineAB = "pipe-ab"
	)

	h, agent, backend := setupACLBackend(t, "pf-test")

	// The funcA function allows every matching UDP IPv4 packet.
	// The funcB function then drops them all.
	publishMatchAllACL(t, h, backend, aclA, aclshm.ActionAllow)
	publishMatchAllACL(t, h, backend, aclB, aclshm.ActionDeny)

	// Wire both single-chain functions into one pipeline in order.
	for _, name := range []string{aclA, aclB} {
		require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
			Name: name, Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain: cpconfig.ChainConfig{
					Name:    name + "_chain",
					Modules: []cpconfig.ChainModuleConfig{{Type: "acl", Name: name}},
				},
			}},
		}))
	}
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name:      pipelineAB,
		Functions: []string{aclA, aclB},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "dummy"}))
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: pipelineAB, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})

	const packetCount = 5
	pkts := make([]gopacket.Packet, packetCount)
	for idx := range packetCount {
		pkts[idx] = dispatchUDPPacket(t)
	}

	result, err := h.HandlePackets(pkts...)
	require.NoError(t, err)
	require.Empty(t, result.Output,
		"allow-then-deny pipeline must not forward any packet to egress")
	require.Len(t, result.Drop, packetCount,
		"allow-then-deny pipeline must drop all packets")
	requireDisposed(t, h, packetCount)

	// The funcB input counter must equal N: the single-chain fast path handed
	// funcA's forwarded packets to funcB intact.
	counters := h.Counters(
		t,
		[]zone.CounterTag{
			{Key: "device", Value: "port0"},
			{Key: "pipeline", Value: pipelineAB},
			{Key: "function", Value: aclB},
			{Key: "kind", Value: "function"},
		},
		nil,
	)
	byName := nativetest.SingleValueCounters(counters)
	require.Equal(t, uint64(packetCount), byName["input"],
		"funcB must receive exactly the packets funcA forwarded (all N)")
}

// TestZeroWeightDeviceEntryDropsAllPackets verifies that a device entry whose
// only input pipeline has weight 0 drops every packet instead of routing it to
// the disabled pipeline.
//
// The input terminal also drops packets that pass the ACL, so an empty output
// does not prove the rule. The receive counter of the ACL shows that the
// disabled pipeline saw no packet.
func TestZeroWeightDeviceEntryDropsAllPackets(t *testing.T) {
	const configName = "zw-dev-acl"

	h, agent, backend := setupACLBackend(t, "zw-dev-test")
	publishMatchAllACL(t, h, backend, configName, aclshm.ActionAllow)

	h.WireChain(t, configName, configName, []cpconfig.ChainModuleConfig{{Type: "acl", Name: configName}})
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "dummy"}))

	// Bind the input pipeline with weight 0, which leaves the device entry's
	// pipeline-map size at 0, so every packet is unroutable.
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 0}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})

	const packetCount = 4
	pkts := make([]gopacket.Packet, packetCount)
	for idx := range packetCount {
		pkts[idx] = dispatchUDPPacket(t)
	}

	result, err := h.HandlePackets(pkts...)
	require.NoError(t, err)
	require.Empty(t, result.Output,
		"zero-weight device entry must not forward any packet to output")
	require.Len(t, result.Drop, packetCount,
		"zero-weight device entry must drop all packets")
	requireDisposed(t, h, packetCount)
	require.Zero(t, moduleCounterPackets(t, h, configName, configName, configName+"_chain", "acl", configName, "rx"))
}

// TestSinglePipelineDeviceForwardsAllPackets verifies that a device entry with a
// single bound pipeline delivers every packet to that pipeline via the
// single-pipeline fast path, rather than losing or duplicating any.
//
// The pipeline chain allows every packet through an ACL and then forwards it to
// the device's output stage via a forward rule, so reaching egress proves the
// fast path delivered the whole batch intact. The input entry point is not
// allowed to transmit directly: only packets routed to the output stage survive.
// Accordingly the function input counter must equal the number of packets handed
// in. The output pipeline is empty: the frames leave it whole and in order, and
// it counts all their packets and bytes in and out.
func TestSinglePipelineDeviceForwardsAllPackets(t *testing.T) {
	const configName = "sp-dev-acl"
	const forwardName = configName + "-fwd"

	h, agent, backend := setupACLBackend(t, "sp-dev-test", "forward")
	publishMatchAllACL(t, h, backend, configName, aclshm.ActionAllow)

	rule := forwardshm.ForwardRule{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port0",
		Mode:       forwardshm.ModeOut,
		Counter:    forwardName,
		Src4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/8")},
	}
	forwardtest.PublishSink(t, h, agent, forwardName, []forwardshm.ForwardRule{rule})

	h.WireInput(t, agent, "port0", configName, []cpconfig.ChainModuleConfig{
		{Type: "acl", Name: configName},
		{Type: "forward", Name: forwardName},
	})

	const packetCount = 5
	frames := make([][]byte, packetCount)
	var totalBytes uint64
	for idx := range frames {
		frames[idx] = append(dispatchUDPPacket(t).Data(), make([]byte, idx)...)
		totalBytes += uint64(len(frames[idx]))
	}

	result, err := h.Round(0, 0, frames...)
	require.NoError(t, err)
	require.Equal(t, frames, result.Output, "the empty output pipeline preserves order and frame lengths")
	require.Empty(t, result.Drop,
		"single-pipeline device must not drop any packet")

	counters := h.Counters(
		t,
		[]zone.CounterTag{
			{Key: "device", Value: "port0"},
			{Key: "pipeline", Value: configName},
			{Key: "function", Value: configName},
			{Key: "kind", Value: "function"},
		},
		nil,
	)
	byName := nativetest.SingleValueCounters(counters)
	require.Equal(t, uint64(packetCount), byName["input"],
		"single-pipeline device dispatch must deliver every packet to the pipeline")

	egress := nativetest.ValueCounters(h.Counters(t, []zone.CounterTag{
		{Key: "device", Value: "port0"},
		{Key: "pipeline", Value: "dummy"},
		{Key: "kind", Value: "pipeline"},
	}, nil))
	want := []uint64{packetCount, totalBytes}
	require.Equal(t, want, egress["input"])
	require.Equal(t, want, egress["output"])
	require.Equal(t, []uint64{0, 0}, egress["reschedule"])
	require.Equal(t, []uint64{0, 0}, egress["drop"])
}

// Test_Dispatch_ReplacesOutputPath verifies that each generation follows
// the new weights, even when only the last function changes.
func Test_Dispatch_ReplacesOutputPath(t *testing.T) {
	dataplane, owner, backend := setupACLBackend(t, "replace-output", "forward")
	publishDemuxForwarder(t, dataplane, owner, "redirect")
	publishMatchAllACL(t, dataplane, backend, "deny", aclshm.ActionDeny)
	dataplane.WireInput(t, owner, "port0", "ingress", []cpconfig.ChainModuleConfig{
		{Type: "forward", Name: "redirect"},
	})

	check := func(delivered int) {
		t.Helper()
		result, err := dataplane.HandlePackets(dispatchUDPPacket(t))
		require.NoError(t, err)
		require.Len(t, result.Output, delivered)
		require.Len(t, result.Drop, 1-delivered)
	}

	check(1)
	bind := func(output ...cpconfig.DevicePipelineConfig) {
		t.Helper()
		dataplane.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
			Name:   "port0",
			Input:  []cpconfig.DevicePipelineConfig{{Name: "ingress", Weight: 1}},
			Output: output,
		})
	}
	disabled := cpconfig.DevicePipelineConfig{Name: "dummy", Weight: 0}
	bind(disabled)
	check(0)
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "empty"}))
	enabled := cpconfig.DevicePipelineConfig{Name: "empty", Weight: 1}
	bind(disabled, enabled)
	check(1)
	bind(enabled, disabled)
	check(1)
	require.Equal(t, uint64(2), countersOf(t, dataplane,
		zone.CounterTag{Key: "device", Value: "port0"},
		zone.CounterTag{Key: "pipeline", Value: "empty"},
		zone.CounterTag{Key: "kind", Value: "pipeline"},
	)["input"])

	bind(cpconfig.DevicePipelineConfig{Name: "dummy", Weight: 1})
	dataplane.WireChain(t, "dummy", "first", nil)
	check(1)
	last := cpconfig.FunctionConfig{Name: "last", Chains: []cpconfig.FunctionChainConfig{
		{Weight: 3, Chain: cpconfig.ChainConfig{Name: "pass"}},
	}}
	require.NoError(t, dataplane.UpdateFunction(last))
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{
		Name: "dummy", Functions: []string{"first", "last"},
	}))
	check(1)
	last.Chains[0].Weight = 0
	require.NoError(t, dataplane.UpdateFunction(last))
	check(0)
	require.Equal(t, uint64(3), countersOf(t, dataplane,
		zone.CounterTag{Key: "device", Value: "port0"},
		zone.CounterTag{Key: "pipeline", Value: "dummy"},
		zone.CounterTag{Key: "function", Value: "first"},
		zone.CounterTag{Key: "kind", Value: "function"},
	)["output"])
	last.Chains[0].Weight = 1
	require.NoError(t, dataplane.UpdateFunction(last))
	check(1)

	last.Chains = append(last.Chains, cpconfig.FunctionChainConfig{
		Chain: cpconfig.ChainConfig{Name: "block", Modules: []cpconfig.ChainModuleConfig{{Type: "acl", Name: "deny"}}},
	})
	require.NoError(t, dataplane.UpdateFunction(last))
	check(1)
	last.Chains[0].Weight, last.Chains[1].Weight = 0, 1
	require.NoError(t, dataplane.UpdateFunction(last))
	check(0)
	last.Chains[0].Weight = 3
	require.NoError(t, dataplane.UpdateFunction(last))
	result, err := dataplane.HandlePacketsWithHashes(demuxHashes, demuxBatch(t)...)
	require.NoError(t, err)
	require.Len(t, result.Output, 3)
	require.Len(t, result.Drop, 2)
	require.Equal(t, uint64(3), moduleCounterPackets(t, dataplane, "dummy", "last", "block", "acl", "deny", "rx"))
}

// TestEmptyPipelineDeviceDropsAllPackets verifies that a device entry with no
// bound input pipelines drops every packet without entering the demux.
//
// This is the no-pipeline edge of the zero-weight rule: there is nothing to
// route to and nothing to dispatch, so the entry drops and returns rather
// than sizing a zero-length scheduling array in the demux.
func TestEmptyPipelineDeviceDropsAllPackets(t *testing.T) {
	h, agent, _ := setupACLBackend(t, "empty-dev-test")

	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "dummy"}))
	// The device input binds no pipeline at all, so the entry has nothing to
	// dispatch to.
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})

	const packetCount = 4
	pkts := make([]gopacket.Packet, packetCount)
	for idx := range packetCount {
		pkts[idx] = dispatchUDPPacket(t)
	}

	result, err := h.HandlePackets(pkts...)
	require.NoError(t, err)
	require.Empty(t, result.Output,
		"device entry with no pipeline must not forward any packet")
	require.Len(t, result.Drop, packetCount,
		"device entry with no pipeline must drop all packets")
}

// requireDisposed verifies that worker zero has counted exactly so many
// dropped packets since the dataplane started.
func requireDisposed(t *testing.T, harness *nativetest.Dataplane, packets int) {
	t.Helper()

	workers, err := harness.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(packets), workers[0].Disposed)
}

// demuxHashes are the hashes of one batch through a parent of two children
// of weights three and one: three packets for the first child's slots, and
// two for the last slot, which the second child takes.
var demuxHashes = []uint32{0, 0, 0, 0xffffffff, 0xffffffff}

// demuxBatch builds the packets of one batch through a hash demux.
func demuxBatch(t *testing.T) []gopacket.Packet {
	t.Helper()

	packets := make([]gopacket.Packet, len(demuxHashes))
	for idx := range packets {
		packets[idx] = dispatchUDPPacket(t)
	}
	return packets
}

// moduleCounterPackets returns the packet count of a module's counter at
// its position in the pipeline of port0 on worker zero.
func moduleCounterPackets(
	t *testing.T,
	h *nativetest.Dataplane,
	pipeline, function, chain, moduleType, moduleName, counter string,
) uint64 {
	t.Helper()

	counters := h.ModuleCounters(t, zone.ModulePosition{
		Device: "port0", Pipeline: pipeline, Function: function, Chain: chain,
		ModuleType: moduleType, ModuleName: moduleName,
	}, []string{counter})
	byName := nativetest.ValueCounters(counters)
	require.Contains(t, byName, counter)
	return byName[counter][0]
}

// countersOf returns the counters of the entity the tags select on worker
// zero, by name.
func countersOf(t *testing.T, h *nativetest.Dataplane, tags ...zone.CounterTag) map[string]uint64 {
	t.Helper()

	return nativetest.SingleValueCounters(h.Counters(t, tags, nil))
}

// publishDemuxForwarder routes every IPv4 packet to the output of port0
// through the forward module of the given name.
func publishDemuxForwarder(t *testing.T, h *nativetest.Dataplane, owner *agent.Agent, name string) {
	t.Helper()

	forwardtest.PublishSink(t, h, owner, name, []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port0",
		Mode:       forwardshm.ModeOut,
		Counter:    name,
		Src4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
	}})
}

// Test_HashDemuxFunction_RunsEachChainOnItsOwnFront verifies that a
// function of two chains lists each packet on the chain its hash
// selects and runs that chain on a front holding exactly these packets.
//
// The heavy chain takes three of the four hash slots and forwards what it
// runs; the light chain takes the fourth and drops what it runs. Two
// rounds must forward six packets and drop four in total, with each chain's
// module counting only its own: a packet reaches no second chain and no
// later round, because a chain's inbox empties into its front.
func Test_HashDemuxFunction_RunsEachChainOnItsOwnFront(t *testing.T) {
	const (
		allowACL    = "demux-allow"
		denyACL     = "demux-deny"
		forwardName = "demux-fwd"
		function    = "demux-fn"
		pipeline    = "demux-pipe"
	)

	h, agent, backend := setupACLBackend(t, "demux-fn-test", "forward")
	publishMatchAllACL(t, h, backend, allowACL, aclshm.ActionAllow)
	publishMatchAllACL(t, h, backend, denyACL, aclshm.ActionDeny)
	publishDemuxForwarder(t, h, agent, forwardName)

	require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
		Name: function,
		Chains: []cpconfig.FunctionChainConfig{
			{Weight: 3, Chain: cpconfig.ChainConfig{
				Name: "heavy",
				Modules: []cpconfig.ChainModuleConfig{
					{Type: "acl", Name: allowACL},
					{Type: "forward", Name: forwardName},
				},
			}},
			{Weight: 1, Chain: cpconfig.ChainConfig{
				Name:    "light",
				Modules: []cpconfig.ChainModuleConfig{{Type: "acl", Name: denyACL}},
			}},
		},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name:      pipeline,
		Functions: []string{function},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "dummy"}))
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: pipeline, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})

	const rounds = 2
	for range rounds {
		result, err := h.HandlePacketsWithHashes(demuxHashes, demuxBatch(t)...)
		require.NoError(t, err)
		require.Len(t, result.Output, 3, "the heavy chain forwards the packets of its slots")
		require.Len(t, result.Drop, 2, "the light chain drops the packets of its slot")
	}

	byName := countersOf(t, h,
		zone.CounterTag{Key: "device", Value: "port0"},
		zone.CounterTag{Key: "pipeline", Value: pipeline},
		zone.CounterTag{Key: "function", Value: function},
		zone.CounterTag{Key: "kind", Value: "function"},
	)
	require.Equal(t, uint64(rounds*5), byName["input"], "the function counts every packet once")
	require.Equal(t, uint64(rounds*3), byName["reschedule"], "and routes what the heavy chain routed to the output entry")
	require.Equal(t, uint64(rounds*2), byName["drop"], "and drops what the light chain dropped")
	require.Equal(t, uint64(rounds*3), moduleCounterPackets(t, h, pipeline, function, "heavy", "acl", allowACL, "rx"),
		"the heavy chain's module sees only the packets listed on the chain")
	require.Equal(t, uint64(rounds*2), moduleCounterPackets(t, h, pipeline, function, "light", "acl", denyACL, "rx"),
		"the light chain's module sees only the packets listed on the chain")
	require.Equal(t, uint64(rounds*2), moduleCounterPackets(t, h, pipeline, function, "light", "acl", denyACL, "drop"),
		"a chain's front starts with no drop of another chain")
}

// Test_HashDemuxDeviceEntry_RunsEachPipelineOnItsOwnFront verifies that
// a device entry of two pipelines lists each packet on the pipeline its
// hash selects and runs that pipeline on a front holding exactly these
// packets.
//
// The passing pipeline takes three of the four hash slots and forwards what
// it runs; the blocking pipeline takes the fourth and drops what it runs.
// Two rounds must forward six packets and drop four in total, with each
// pipeline counting only its own.
func Test_HashDemuxDeviceEntry_RunsEachPipelineOnItsOwnFront(t *testing.T) {
	const (
		allowACL      = "entry-allow"
		denyACL       = "entry-deny"
		forwardName   = "entry-fwd"
		passPipeline  = "entry-pass"
		blockPipeline = "entry-block"
	)

	h, agent, backend := setupACLBackend(t, "entry-demux-test", "forward")
	publishMatchAllACL(t, h, backend, allowACL, aclshm.ActionAllow)
	publishMatchAllACL(t, h, backend, denyACL, aclshm.ActionDeny)
	publishDemuxForwarder(t, h, agent, forwardName)

	require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
		Name: passPipeline,
		Chains: []cpconfig.FunctionChainConfig{{Weight: 1, Chain: cpconfig.ChainConfig{
			Name: passPipeline + "_chain",
			Modules: []cpconfig.ChainModuleConfig{
				{Type: "acl", Name: allowACL},
				{Type: "forward", Name: forwardName},
			},
		}}},
	}))
	require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
		Name: blockPipeline,
		Chains: []cpconfig.FunctionChainConfig{{Weight: 1, Chain: cpconfig.ChainConfig{
			Name:    blockPipeline + "_chain",
			Modules: []cpconfig.ChainModuleConfig{{Type: "acl", Name: denyACL}},
		}}},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name:      passPipeline,
		Functions: []string{passPipeline},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name:      blockPipeline,
		Functions: []string{blockPipeline},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "dummy"}))
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name: "port0",
		Input: []cpconfig.DevicePipelineConfig{
			{Name: passPipeline, Weight: 3},
			{Name: blockPipeline, Weight: 1},
		},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})

	const rounds = 2
	for range rounds {
		result, err := h.HandlePacketsWithHashes(demuxHashes, demuxBatch(t)...)
		require.NoError(t, err)
		require.Len(t, result.Output, 3, "the passing pipeline forwards the packets of its slots")
		require.Len(t, result.Drop, 2, "the blocking pipeline drops the packets of its slot")
	}

	pipelineCounters := func(pipeline string) map[string]uint64 {
		return countersOf(t, h,
			zone.CounterTag{Key: "device", Value: "port0"},
			zone.CounterTag{Key: "pipeline", Value: pipeline},
			zone.CounterTag{Key: "kind", Value: "pipeline"},
		)
	}
	passing := pipelineCounters(passPipeline)
	blocking := pipelineCounters(blockPipeline)
	require.Equal(t, uint64(rounds*3), passing["input"], "the passing pipeline counts its packets")
	require.Equal(t, uint64(rounds*3), passing["reschedule"], "and routes them to the output entry")
	require.Equal(t, uint64(rounds*2), blocking["input"], "the blocking pipeline counts its packets")
	require.Equal(t, uint64(rounds*2), blocking["drop"], "and drops them")
}

// Test_HashDemux_SelectsByWeightShares verifies that a hash selects the
// child whose share of the hash range holds it, whatever divisor the
// weights have in common, for the chains of a function and the pipelines
// of a device entry.
//
// The expected child is the one a run per unit of the configured weight
// gives the hash. The hashes stand on both sides of every edge between
// two children and at both ends of the range. Odd children drop what they
// run and even ones forward it, and the module counters of each child must
// add up to its packets.
func Test_HashDemux_SelectsByWeightShares(t *testing.T) {
	weights := [][]uint64{
		{2000, 4000},
		{1, 2},
		{2001, 4000},
		{0, 20, 0, 10},
		{0, 65535},
		{13107, 52428},
		{32767, 32768},
	}
	for _, weights := range weights {
		t.Run(fmt.Sprint(weights), func(t *testing.T) {
			sum := uint64(0)
			for _, weight := range weights {
				sum += weight
			}
			hashes := []uint32{0, math.MaxUint32}
			edge := uint64(0)
			for _, weight := range weights[:len(weights)-1] {
				edge += weight
				first := (edge<<32 + sum - 1) / sum
				hashes = append(hashes, uint32(first), uint32(max(first, 1)-1))
			}
			want := make([]uint64, len(weights))
			var forwarded []uint16
			packets := make([]gopacket.Packet, len(hashes))
			for idx, hash := range hashes {
				slot := uint64(hash) * sum >> 32
				child := 0
				for slot >= weights[child] {
					slot -= weights[child]
					child++
				}
				want[child]++
				port := uint16(1000 + idx)
				packets[idx] = dispatchUDPPacketFrom(t, layers.UDPPort(port))
				if child%2 == 0 {
					forwarded = append(forwarded, port)
				}
			}

			for _, level := range []string{"function", "device"} {
				t.Run(level, func(t *testing.T) {
					h, owner, backend := setupACLBackend(t, "shares", "forward")
					publishMatchAllACL(t, h, backend, "allow", aclshm.ActionAllow)
					publishMatchAllACL(t, h, backend, "deny", aclshm.ActionDeny)
					publishDemuxForwarder(t, h, owner, "send")
					var chains []cpconfig.FunctionChainConfig
					for idx, weight := range weights {
						modules := []cpconfig.ChainModuleConfig{{Type: "acl", Name: "allow"}, {Type: "forward", Name: "send"}}
						if idx%2 == 1 {
							modules = []cpconfig.ChainModuleConfig{{Type: "acl", Name: "deny"}}
						}
						chains = append(chains, cpconfig.FunctionChainConfig{
							Weight: weight,
							Chain:  cpconfig.ChainConfig{Name: fmt.Sprintf("child%d", idx), Modules: modules},
						})
					}
					functions := []cpconfig.FunctionConfig{{Name: "parent", Chains: chains}}
					input := []cpconfig.DevicePipelineConfig{{Name: "parent", Weight: 1}}
					if level == "device" {
						functions, input = nil, nil
						for idx, chain := range chains {
							chain.Weight = 1
							functions = append(functions, cpconfig.FunctionConfig{
								Name: chain.Chain.Name, Chains: []cpconfig.FunctionChainConfig{chain},
							})
							input = append(input, cpconfig.DevicePipelineConfig{Name: chain.Chain.Name, Weight: weights[idx]})
						}
					}
					for _, function := range functions {
						require.NoError(t, h.UpdateFunction(function))
						require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
							Name: function.Name, Functions: []string{function.Name},
						}))
					}
					require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "dummy"}))
					h.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
						Name: "port0", Input: input,
						Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
					})

					result, err := h.HandlePacketsWithHashes(hashes, packets...)

					require.NoError(t, err)
					var output []uint16
					for _, packet := range result.Output {
						output = append(output, packet.SrcPort)
					}
					require.ElementsMatch(t, forwarded, output, "the packets the even children forward")
					requireDisposed(t, h, len(packets)-len(forwarded))
					for idx, count := range want {
						child, acl := fmt.Sprintf("child%d", idx), "allow"
						if idx%2 == 1 {
							acl = "deny"
						}
						parent := child
						if level == "function" {
							parent = "parent"
						}
						require.Equal(t, count, moduleCounterPackets(t, h, parent, parent, child, "acl", acl, "rx"), "packets of %s", child)
					}
				})
			}
		})
	}
}

// Test_ZeroWeightChains_DropAllPackets verifies that a function of two
// chains of weight zero drops every packet and that neither chain's
// module sees one.
//
// Both chains hold modules that would forward traffic, so a packet that
// reached a chain would leave in the output. Every packet must drop, and
// each chain's module must count no packet.
func Test_ZeroWeightChains_DropAllPackets(t *testing.T) {
	const (
		allowACL    = "zw-many-allow"
		forwardName = "zw-many-fwd"
		function    = "zw-many-fn"
	)

	h, agent, backend := setupACLBackend(t, "zw-many-test", "forward")
	publishMatchAllACL(t, h, backend, allowACL, aclshm.ActionAllow)
	publishDemuxForwarder(t, h, agent, forwardName)

	chains := make([]cpconfig.FunctionChainConfig, 0, 2)
	for _, chain := range []string{"first", "second"} {
		chains = append(chains, cpconfig.FunctionChainConfig{
			Weight: 0,
			Chain: cpconfig.ChainConfig{
				Name: chain,
				Modules: []cpconfig.ChainModuleConfig{
					{Type: "acl", Name: allowACL},
					{Type: "forward", Name: forwardName},
				},
			},
		})
	}
	require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{Name: function, Chains: chains}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name:      function,
		Functions: []string{function},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "dummy"}))
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: function, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})

	packets := demuxBatch(t)
	result, err := h.HandlePackets(packets...)
	require.NoError(t, err)
	require.Empty(t, result.Output, "no chain of weight zero may forward a packet")
	require.Len(t, result.Drop, len(packets), "every packet drops")

	for _, chain := range []string{"first", "second"} {
		require.Zero(t, moduleCounterPackets(t, h, function, function, chain, "acl", allowACL, "rx"),
			"the chain %q sees no packet", chain)
	}
}

// Test_Dispatch_SingleChainAfterSplit verifies that a later function
// receives only survivors and the device counts drops and redirects once.
func Test_Dispatch_SingleChainAfterSplit(t *testing.T) {
	h, owner, backend := setupACLBackend(t, "split-forward", "forward")
	publishMatchAllACL(t, h, backend, "block", aclshm.ActionDeny)
	publishDemuxForwarder(t, h, owner, "send")
	require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
		Name: "split",
		Chains: []cpconfig.FunctionChainConfig{
			{Weight: 3, Chain: cpconfig.ChainConfig{Name: "wire"}},
			{Weight: 1, Chain: cpconfig.ChainConfig{
				Name: "deny", Modules: []cpconfig.ChainModuleConfig{{Type: "acl", Name: "block"}},
			}},
		},
	}))
	require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
		Name: "forward",
		Chains: []cpconfig.FunctionChainConfig{{Weight: 1, Chain: cpconfig.ChainConfig{
			Name: "out", Modules: []cpconfig.ChainModuleConfig{{Type: "forward", Name: "send"}},
		}}},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "in", Functions: []string{"split", "forward"}}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "egress"}))
	h.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "egress", Weight: 1}},
	})
	for range 2 {
		result, err := h.HandlePacketsWithHashes(demuxHashes, demuxBatch(t)...)
		require.NoError(t, err)
		require.Len(t, result.Output, 3)
		require.Len(t, result.Drop, 2)
	}
	device := countersOf(t, h, zone.CounterTag{Key: "kind", Value: "device"}, zone.CounterTag{Key: "device", Value: "port0"})
	require.Equal(t, uint64(10), device["input_rx"])
	require.Equal(t, uint64(10), device["input_entry"])
	require.Zero(t, device["input_tx"])
	require.Equal(t, uint64(6), device["output_entry"])
	require.Equal(t, uint64(6), device["output_tx"])
	require.Zero(t, device["output_drop"])
	require.Equal(t, uint64(4), device["input_drop"])
	require.Equal(t, uint64(6), device["input_reschedule"])
	require.Equal(t, uint64(6), moduleCounterPackets(t, h, "in", "forward", "out", "forward", "send", "rx"))
	require.Zero(t, moduleCounterPackets(t, h, "in", "forward", "out", "forward", "send", "drop"))
}

// laterFunctionPaths are the two ways from the first function of a pipeline
// to a later one of a single chain.
//
// The entry runs from its prepared calls when every function has a single
// chain with modules. A last function whose chain is empty passes all packets
// on, but leaves the entry without such calls.
var laterFunctionPaths = []struct {
	name string
	last []string
}{
	{name: "prepared calls"},
	{name: "no prepared calls", last: []string{"wire"}},
}

// publishSingleChain publishes a function of one chain, both of the name
// given. Without modules the function passes every packet on.
func publishSingleChain(t *testing.T, h *nativetest.Dataplane, name string, modules ...cpconfig.ChainModuleConfig) {
	t.Helper()

	require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
		Name: name,
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1, Chain: cpconfig.ChainConfig{Name: name, Modules: modules},
		}},
	}))
}

// Test_Dispatch_LaterFunctionSeesNoEarlierDrops verifies that a module of
// the second function finds only the drops of its own chain on its front.
//
// The first function drops the frames that are not UDP and the second one
// the rest, ahead of a capture of dropped packets. The capture takes a
// burst of the drops it finds and counts the others as skipped.
func Test_Dispatch_LaterFunctionSeesNoEarlierDrops(t *testing.T) {
	// The frames the slowest capture rate takes at one instant.
	const burst = 32

	for _, tc := range laterFunctionPaths {
		t.Run(tc.name, func(t *testing.T) {
			capture := pdumptest.NewCapture(t, nativetest.Config{
				CPMemory: uint64(dispatchCPSize),
				DPMemory: uint64(dispatchDPSize),
				Modules:  []string{"acl"},
			})
			owner := capture.AttachAgent(t, "acl", uint64(dispatchMemSize))
			backend := acl.NewBackend(owner, cpconfig.WithDelivery(capture.Deliver))
			publishMatchAllACL(t, capture.Dataplane, backend, "allow", aclshm.ActionAllow)
			publishMatchAllACL(t, capture.Dataplane, backend, "deny", aclshm.ActionDeny)

			require.NoError(t, capture.SetTime(time.Unix(1_700_000_000, 0)))
			capture.NewRing("drops", 64<<10, ringshm.DefaultPublishBatch)
			capture.Publish(pdumpshm.Config{
				Program: pdumptest.AcceptAll,
				Mode:    uint32(layout.PdumpDrops),
				RatePPS: 1,
				Ring:    "drops",
			}, cpconfig.ChainModuleConfig{Type: "acl", Name: "deny"})
			publishSingleChain(t, capture.Dataplane, "first", cpconfig.ChainModuleConfig{Type: "acl", Name: "allow"})
			publishSingleChain(t, capture.Dataplane, "wire")
			require.NoError(t, capture.UpdatePipeline(cpconfig.PipelineConfig{
				Name: "capture", Functions: append([]string{"first", "capture"}, tc.last...),
			}))

			var frames [][]byte
			for range burst + 1 {
				frames = append(frames, dispatchUDPPacket(t).Data())
			}
			for range 4 {
				frames = append(frames, pdumptest.Frame(t, pdumptest.MinFrameSize, 0))
			}
			result, err := capture.Round(0, 0, frames...)
			require.NoError(t, err)
			require.Len(t, result.Drop, len(frames))
			requireDisposed(t, capture.Dataplane, len(frames))

			skipped := moduleCounterPackets(t, capture.Dataplane, "capture", "capture", "capture", pdumpshm.ModuleType, pdumptest.Name, "pdump_rate_skipped")
			require.Equal(t, uint64(1), skipped, "the capture must count the drops of its own chain only")
		})
	}
}

// Test_Dispatch_LaterFunctionsAfterDrops verifies that the packets the first
// function lets through pass the later ones in order, and that only those it
// refuses are dropped.
func Test_Dispatch_LaterFunctionsAfterDrops(t *testing.T) {
	for _, tc := range laterFunctionPaths {
		t.Run(tc.name, func(t *testing.T) {
			h, owner, backend := setupACLBackend(t, "survivors", "forward")
			publishMatchAllACL(t, h, backend, "allow", aclshm.ActionAllow)
			forwardtest.PublishSink(t, h, owner, "send", forwardtest.AllRules("port0"))
			publishSingleChain(t, h, "first", cpconfig.ChainModuleConfig{Type: "acl", Name: "allow"})
			publishSingleChain(t, h, "second", cpconfig.ChainModuleConfig{Type: "acl", Name: "allow"})
			publishSingleChain(t, h, "third", cpconfig.ChainModuleConfig{Type: "acl", Name: "allow"})
			publishSingleChain(t, h, "send", cpconfig.ChainModuleConfig{Type: "forward", Name: "send"})
			publishSingleChain(t, h, "wire")
			require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
				Name: "egress", Functions: append([]string{"first", "second", "third"}, tc.last...),
			}))
			require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "in", Functions: []string{"send"}}))
			h.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
				Name:   "port0",
				Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
				Output: []cpconfig.DevicePipelineConfig{{Name: "egress", Weight: 1}},
			})

			// The access list takes UDP only.
			passed := [][]byte{
				dispatchUDPPacketFrom(t, 1).Data(),
				dispatchUDPPacketFrom(t, 2).Data(),
				dispatchUDPPacketFrom(t, 3).Data(),
			}
			refused := [][]byte{
				pdumptest.Frame(t, pdumptest.MinFrameSize, 1),
				pdumptest.Frame(t, pdumptest.MinFrameSize, 2),
			}
			result, err := h.Round(0, 0, passed[0], refused[0], passed[1], refused[1], passed[2])
			require.NoError(t, err)
			require.Equal(t, passed, result.Output, "the packets the first function lets through leave in order")
			require.Equal(t, refused, result.Drop, "only the packets it refuses are dropped")

			received := moduleCounterPackets(t, h, "egress", "third", "third", "acl", "allow", "rx")
			require.Equal(t, uint64(len(passed)), received, "the third function receives all of them")
		})
	}
}
