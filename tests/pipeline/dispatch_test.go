// Package pipeline_test holds regression tests for the dataplane pipeline
// dispatch logic implemented in lib/dataplane/pipeline/pipeline.c.
//
// The tests here lock in the correctness rules of the single-chain fast path
// added to function_ectx_process and of its device-entry counterpart added to
// device_entry_ectx_dispatch:
//
//  1. A function whose chains are all zero-weight must DROP all packets
//     rather than route them to a disabled chain.
//
//  2. The single-chain fast path runs each function on its own packet front,
//     so two single-chain functions chained in one pipeline hand packets from
//     the first to the second intact and drop exactly what the chain drops.
//
//  3. A device entry whose pipelines are all zero-weight must DROP all packets
//     rather than route them to a disabled pipeline.
//
//  4. The single-pipeline fast path delivers the whole batch to the one bound
//     pipeline intact.
package pipeline_test

import (
	"net"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/xnetip"
	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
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
	udp := layers.UDP{SrcPort: 12345, DstPort: 80}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip4))
	return xpacket.LayersToPacket(t, &eth, &ip4, &udp)
}

// setupACLBackend creates a single-device harness with the acl module loaded
// and returns it together with an attached agent and ACL backend.
func setupACLBackend(
	t *testing.T,
	agentName string,
	extraModules ...string,
) (*dataplaneut.Harness, *ffi.Agent, acl.Backend) {
	t.Helper()

	modules := append([]string{"acl"}, extraModules...)
	cfg := dataplaneut.Config{
		CPMemory:      uint64(dispatchCPSize),
		DPMemory:      uint64(dispatchDPSize),
		WorkerCount:   1,
		Devices:       []string{"port0"},
		Modules:       modules,
		DevicesToLoad: []string{"plain"},
	}
	h, err := dataplaneut.NewHarness(cfg)
	require.NoError(t, err)
	t.Cleanup(h.Free)

	agent, err := h.SharedMemory().AgentAttach(agentName, 0, dispatchMemSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	backend := acl.NewBackend(h.NativeAgent(t, agent), cpconfig.WithDelivery(h.NativeDelivery(t)))
	return h, agent, backend
}

// publishMatchAllACL creates an ACL module whose single rule matches every
// IPv4 UDP packet with the given action and publishes it to shared memory.
//
// The created handle is freed via t.Cleanup.
func publishMatchAllACL(t *testing.T, backend acl.Backend, name string, action uint32) {
	t.Helper()

	rule := aclshm.ACLRule{
		Actions:       []aclshm.ACLAction{{Kind: action}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: filter.PortRanges{{From: 0, To: 65535}},
		DstPortRanges: filter.PortRanges{{From: 0, To: 65535}},
		ProtoRanges: filter.ProtoRanges{
			filter.NewProtoRange(uint8(layers.IPProtocolUDP), filter.AnySubtype()),
		},
		Fragment: filter.FragmentAny,
	}
	handle, err := backend.NewModule(name, []aclshm.ACLRule{rule}, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Free() })
	require.NoError(t, backend.UpdateModule(handle))
}

// TestZeroWeightFunctionDropsAllPackets verifies that a function whose only
// chain has weight 0 drops every packet instead of running its disabled chain.
//
// The chain is an allow-all ACL that would forward every packet if it ran, so
// the drop is observable as an empty output. Without the dispatch guard a
// zero-weight chain would instead process traffic.
func TestZeroWeightFunctionDropsAllPackets(t *testing.T) {
	const configName = "zw-acl"

	h, agent, backend := setupACLBackend(t, "zw-test")
	publishMatchAllACL(t, backend, configName, aclshm.ActionAllow)

	// Register an ACL function whose single chain has weight 0, which the
	// dataplane treats as fully disabled.
	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: configName,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 0,
			Chain: ffi.ChainConfig{
				Name:    configName + "_chain",
				Modules: []ffi.ChainModuleConfig{{Type: "acl", Name: configName}},
			},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{
		Name:      configName,
		Functions: []string{configName},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "dummy"}))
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
	publishMatchAllACL(t, backend, aclA, aclshm.ActionAllow)
	publishMatchAllACL(t, backend, aclB, aclshm.ActionDeny)

	// Wire both single-chain functions into one pipeline in order.
	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: aclA,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name:    aclA + "_chain",
				Modules: []ffi.ChainModuleConfig{{Type: "acl", Name: aclA}},
			},
		}},
	}))
	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: aclB,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name:    aclB + "_chain",
				Modules: []ffi.ChainModuleConfig{{Type: "acl", Name: aclB}},
			},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{
		Name:      pipelineAB,
		Functions: []string{aclA, aclB},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "dummy"}))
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
	byName := dataplaneut.SingleValueCounters(counters)
	require.Equal(t, uint64(packetCount), byName["input"],
		"funcB must receive exactly the packets funcA forwarded (all N)")
}

// TestZeroWeightDeviceEntryDropsAllPackets verifies that a device entry whose
// only input pipeline has weight 0 drops every packet instead of routing it to
// the disabled pipeline.
//
// The pipeline is an allow-all ACL that would forward every packet if it ran,
// so the drop is observable as an empty output. This is the device-entry analog
// of the zero-weight function rule: a zero pipeline-map size must drop, not
// dispatch.
func TestZeroWeightDeviceEntryDropsAllPackets(t *testing.T) {
	const configName = "zw-dev-acl"

	h, agent, backend := setupACLBackend(t, "zw-dev-test")
	publishMatchAllACL(t, backend, configName, aclshm.ActionAllow)

	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: configName,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name:    configName + "_chain",
				Modules: []ffi.ChainModuleConfig{{Type: "acl", Name: configName}},
			},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{
		Name:      configName,
		Functions: []string{configName},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "dummy"}))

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
// in.
func TestSinglePipelineDeviceForwardsAllPackets(t *testing.T) {
	const configName = "sp-dev-acl"
	const forwardName = configName + "-fwd"

	h, agent, backend := setupACLBackend(t, "sp-dev-test", "forward")
	publishMatchAllACL(t, backend, configName, aclshm.ActionAllow)

	forwardBackend := forward.NewBackend(h.NativeAgent(t, agent), cpconfig.WithDelivery(h.NativeDelivery(t)))
	rule := forwardshm.ForwardRule{
		Target:  "port0",
		Mode:    forwardshm.ModeOut,
		Counter: forwardName,
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/8")},
	}
	handle, err := forwardBackend.Update(
		forwardName, forward.RuleSet{Compiled: []forwardshm.ForwardRule{rule}},
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Free() })

	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: configName,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name: configName + "_chain",
				Modules: []ffi.ChainModuleConfig{
					{Type: "acl", Name: configName},
					{Type: "forward", Name: forwardName},
				},
			},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{
		Name:      configName,
		Functions: []string{configName},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "dummy"}))
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})

	const packetCount = 5
	pkts := make([]gopacket.Packet, packetCount)
	for idx := range packetCount {
		pkts[idx] = dispatchUDPPacket(t)
	}

	result, err := h.HandlePackets(pkts...)
	require.NoError(t, err)
	require.Len(t, result.Output, packetCount,
		"single-pipeline device must forward every packet to egress")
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
	byName := dataplaneut.SingleValueCounters(counters)
	require.Equal(t, uint64(packetCount), byName["input"],
		"single-pipeline device dispatch must deliver every packet to the pipeline")
}

// TestEmptyPipelineDeviceDropsAllPackets verifies that a device entry with no
// bound input pipelines drops every packet without entering the demux.
//
// This is the no-pipeline edge of the zero-weight rule: there is nothing to
// route to and nothing to dispatch, so the entry drops and returns rather
// than sizing a zero-length scheduling array in the demux.
func TestEmptyPipelineDeviceDropsAllPackets(t *testing.T) {
	h, agent, _ := setupACLBackend(t, "empty-dev-test")

	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "dummy"}))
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
