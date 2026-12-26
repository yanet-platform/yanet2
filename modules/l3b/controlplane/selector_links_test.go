//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"encoding/binary"
	"hash/crc32"
	"math"
	"net"
	"net/netip"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func selectorLinks(t *testing.T, config objectshm.VirtualServiceConfig, ring []uint32, decap bool) (*nativetest.Dataplane, *layout.L3bSessionTableObject) {
	t.Helper()
	modules := []string{"l3b", "forward"}
	if decap {
		modules = append(modules, "decap")
	}
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     2,
		CPMemory:    128 << 20,
		Devices:     []string{"port0", "port1"},
		DeviceTypes: []string{"plain"},
		Modules:     modules,
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	owner, err := agent.Attach(instance, "l3b", 32<<20)
	require.NoError(t, err)
	table, err := objectshm.NewSessionTable(owner, "shared", 2, 64, 16)
	require.NoError(t, err)
	service, err := objectshm.NewVirtualService(owner, "shared", config, table)
	require.NoError(t, err)
	allowNativePackets(t, owner, service)
	activateSelector(t, service, ring)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{service.Object(), table.Object()}, delivery))
	topology, err := agent.Attach(instance, "topology", 32<<20)
	require.NoError(t, err)
	all := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	sink, err := forwardshm.NewConfig(topology, "sink", []forwardshm.ForwardRule{{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Mode: forwardshm.ModeOut, Src4s: all, Dst4s: all}})
	require.NoError(t, err)
	configs := []*layout.CpModule{sink}
	for _, name := range []string{"left", "right"} {
		if decap {
			strip, err := decapshm.NewConfig(topology, name, []netip.Prefix{
				netip.MustParsePrefix("2001:db8::2/128"), netip.MustParsePrefix("203.0.113.2/32"),
			})
			require.NoError(t, err)
			configs = append(configs, strip)
			if name == "right" {
				continue
			}
		}
		module, err := moduleshm.NewConfig(owner, name, []moduleshm.DestinationFilterRule{{
			VirtualService: "shared",
			Net4s:          all,
			ProtoRanges:    filter.ProtoRanges{{From: 17 << 8, To: 17<<8 | 255}},
		}})
		require.NoError(t, err)
		configs = append(configs, module)
	}
	require.NoError(t, cpconfig.UpdateModules(instance, configs, delivery))
	for _, name := range []string{"left", "right"} {
		chain := []cpconfig.ChainModuleConfig{{Type: "l3b", Name: name}, {Type: "forward", Name: "sink"}}
		if decap {
			// The priming path leaves the captured label intact by bypassing L3B.
			if name == "right" {
				chain = chain[1:]
			}
			chain = append([]cpconfig.ChainModuleConfig{{Type: "decap", Name: "left"}, {Type: "decap", Name: "right"}}, chain...)
		}
		dataplane.WireChain(t, name, name, chain)
	}
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "out"}))
	output := []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}}
	dataplane.UpdatePlainDevices(t, topology,
		cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "left", Weight: 1}}, Output: output},
		cpconfig.DeviceConfig{Name: "port1", Input: []cpconfig.DevicePipelineConfig{{Name: "right", Weight: 1}}, Output: output},
	)
	return dataplane, (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
}

func activateSelector(t *testing.T, service *objectshm.VirtualService, ring []uint32) {
	t.Helper()
	(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).Incarnation = [32]byte{7}
	for idx := range uint32(2) {
		require.NoError(t, service.SetRealServerState(idx, true))
	}
	require.NoError(t, service.UpdateRing(ring))
}

// Test_L3B_WRRLinks verifies that both module bindings continue each worker's
// position through descriptor replacement, even across unsigned wrap.
func Test_L3B_WRRLinks(t *testing.T) {
	config := sessionConfig()
	config.RingCapacity = 3
	ring := []uint32{0, 0, 1}
	dataplane, table := selectorLinks(t, config, ring, false)
	instance := dataplane.Instance()
	previous, err := instance.Pin()
	require.NoError(t, err)
	defer previous.Release()
	require.EqualValues(t, 2, table.WorkerCount)
	cursors := unsafe.Slice(table.WorkerCursors.Get(), 2)
	cursors[1] = math.MaxUint64 - 1
	send := func(worker int, link uint16, port uint16, destination byte, first, second uint64) {
		t.Helper()
		frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", port, 80)
		result, err := dataplane.Round(worker, link, frame)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		require.Len(t, result.Output[0], len(frame)+20)
		require.Equal(t, []byte{192, 0, 2, destination}, result.Output[0][30:34])
		require.Equal(t, []uint64{first, second}, cursors)
	}
	send(0, 0, 51001, 1, 1, math.MaxUint64-1)
	send(0, 1, 51002, 2, 2, math.MaxUint64-1)
	send(1, 1, 51003, 1, 2, math.MaxUint64)
	// Crossing to another link and worker must hit B without consuming a slot.
	send(1, 0, 51002, 2, 2, math.MaxUint64)
	front := table.Table.Head.Load()
	require.EqualValues(t, 3, front.KeyCursor)
	successor, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	require.Same(t, previous.Gen, instance.Cp.CpConfigGen.Load())
	replacement, err := objectshm.NewReplacement(successor, previous, "shared", config)
	require.NoError(t, err)
	allowNativePackets(t, successor, replacement)
	activateSelector(t, replacement, ring)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{replacement.Object()}, cpconfig.WithDelivery(dataplane.Deliver)))
	current, err := instance.Pin()
	require.NoError(t, err)
	defer current.Release()
	require.NotSame(t, previous.Gen, current.Gen)
	require.NotSame(t, previous.LookupObject(objectshm.VirtualServiceObjectType, "shared"), current.LookupObject(objectshm.VirtualServiceObjectType, "shared"))
	require.Same(t, replacement.Object(), current.LookupObject(objectshm.VirtualServiceObjectType, "shared"))
	require.Same(t, &table.CpObject, current.LookupObject(objectshm.SessionTableObjectType, "shared"))
	require.Same(t, table, (*layout.L3bVirtualServiceObject)(unsafe.Pointer(replacement.Object())).VirtualService.SessionTable.Get())
	previous.Release()
	require.Same(t, front, table.Table.Head.Load())
	require.Same(t, &cursors[0], table.WorkerCursors.Get())
	send(0, 0, 51002, 2, 2, math.MaxUint64)
	send(1, 0, 51004, 1, 2, 0)
	send(0, 1, 51005, 1, 3, 0)
	send(1, 1, 51006, 1, 3, 1)
	send(1, 0, 51007, 2, 3, 2)
	require.EqualValues(t, 7, front.KeyCursor)
}

// Test_L3B_HashDecapReuse verifies that a fresh frame forgets the old label
// while nested tunnels retain only the last removed IPv6 label.
func Test_L3B_HashDecapReuse(t *testing.T) {
	config := sessionConfig()
	config.SchedulerFlags, config.Flags = 0, objectshm.UDPOps
	config.HashMask, config.IndexMask, config.RingCapacity = math.MaxUint32, math.MaxUint32, 3
	ring := []uint32{0, 0, 1}
	dataplane, table := selectorLinks(t, config, ring, true)
	reader, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer reader.Release()
	inner := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 53001, 80)
	input := append([]byte{17}, inner[26:38]...)
	castagnoli := crc32.MakeTable(crc32.Castagnoli)
	choose := func(label uint32) byte {
		data := binary.LittleEndian.AppendUint32(input, label)
		hash := ^crc32.Update(math.MaxUint32, castagnoli, data)
		return byte(ring[hash%3] + 1)
	}
	// Select a vector that distinguishes losing the label from retaining it.
	label := uint32(0xabc00)
	for label < 0xabd00 && choose(label) == choose(0) {
		label++
	}
	require.NotEqual(t, choose(0), choose(label))
	wrap := func(frame []byte, ipv6 bool, flow uint32) []byte {
		t.Helper()
		protocol := layers.IPProtocol(4)
		if frame[14]>>4 == 6 {
			protocol = 41
		}
		ethernet := &layers.Ethernet{SrcMAC: frame[6:12], DstMAC: frame[:6], EthernetType: layers.EthernetTypeIPv4}
		var header gopacket.SerializableLayer = &layers.IPv4{Version: 4, TTL: 64, Protocol: protocol, SrcIP: net.IPv4(203, 0, 113, 1), DstIP: net.IPv4(203, 0, 113, 2)}
		if ipv6 {
			ethernet.EthernetType = layers.EthernetTypeIPv6
			header = &layers.IPv6{Version: 6, TrafficClass: 0xb9, FlowLabel: flow, NextHeader: protocol, HopLimit: 64, SrcIP: net.ParseIP("2001:db8::1"), DstIP: net.ParseIP("2001:db8::2")}
		}
		buffer := gopacket.NewSerializeBuffer()
		require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, ethernet, header, gopacket.Payload(frame[14:])))
		return buffer.Bytes()
	}
	marked := wrap(inner, true, label)
	plain := wrap(inner, false, 0)
	for _, tc := range []struct {
		name  string
		frame []byte
		want  uint32
	}{
		{"fresh ingress", inner, 0},
		{"IPv4 only", plain, 0},
		{"IPv6 capture", marked, label},
		{"IPv4 preserves", wrap(plain, true, label), label},
		{"IPv6 replaces", wrap(wrap(inner, true, 0), true, label), 0},
		{"IPv6 after IPv4", wrap(marked, false, 0), label},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prime, original, err := dataplane.RoundWithBufferID(1, marked)
			require.NoError(t, err)
			require.NotZero(t, original)
			require.Empty(t, prime.Drop)
			require.Len(t, prime.Output, 1)
			require.Equal(t, inner[14:], prime.Output[0][14:])
			require.Equal(t, label, prime.OutputDescriptors[0].FlowLabel)
			result, reused, err := dataplane.RoundWithBufferID(0, tc.frame)
			require.NoError(t, err)
			require.Equal(t, original, reused, "allocator did not recycle the primed input slot")
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			require.Len(t, result.Output[0], len(inner)+20)
			require.Equal(t, inner[14:], result.Output[0][34:])
			require.Equal(t, []byte{192, 0, 2, choose(tc.want)}, result.Output[0][30:34])
			require.Equal(t, tc.want, result.OutputDescriptors[0].FlowLabel)
			require.Zero(t, table.Table.Head.Load().KeyCursor)
		})
	}
}
