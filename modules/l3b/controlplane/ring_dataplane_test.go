package l3b_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3B_RingGoWriterAndCReader verifies that with a Go writer replacing
// the ring under the C reader, every packet is forwarded once or dropped and
// none reaches a real that only mixed ring words select; the run counts only
// once replacement, drops and accepted packets were observed together.
func Test_L3B_RingGoWriterAndCReader(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: uint64(128 * datasize.MB), DPMemory: uint64(64 * datasize.MB),
		Devices: []string{"port0"}, DeviceTypes: []string{"plain"},
		Modules: []string{"l3b", "forward"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "l3b", uint64(64*datasize.MB))
	require.NoError(t, err)
	table, err := objectshm.NewSessionTable(owner, "ring", 1, 1<<18, 4096)
	require.NoError(t, err)
	config := objectshm.VirtualServiceConfig{
		IndexMask: 2047, RingCapacity: 1536, SchedulerFlags: 1,
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		}},
	}
	addresses := []netip.Addr{}
	for index := range 4 {
		address := netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", index+1))
		addresses = append(addresses, address)
		config.RealServers = append(config.RealServers, objectshm.RealServer{
			Type: objectshm.IPv4, DestinationAddress: address, SourceNet: xnetip.MustParseNetwork("198.51.100.0/24"),
		})
	}
	service, err := objectshm.NewVirtualService(owner, "ring", config, table)
	require.NoError(t, err)
	for index := range uint32(4) {
		require.NoError(t, service.SetRealServerState(index, true))
	}
	ringA, ringB := make([]uint32, 1024), make([]uint32, 1536)
	for index := range ringA {
		if index < 512 {
			ringA[index] = 2
		}
	}
	for index := range ringB {
		ringB[index] = 1
		if index >= 512 && index < 1024 {
			ringB[index] = 3
		}
	}
	require.NoError(t, service.UpdateRing(ringA))
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	require.NoError(t, cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{service.Object(), table.Object()}, options...))
	module, err := moduleshm.NewConfig(owner, "test", []moduleshm.DestinationFilterRule{{
		VirtualService: "ring", Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		ProtoRanges: filter.ProtoRanges{{From: 17 << 8, To: 17<<8 | 255}},
	}})
	require.NoError(t, err)
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port0", Mode: forwardshm.ModeOut,
		Src4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
	}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module, sink}, options...))
	require.NoError(t, cpconfig.UpdateFunctions(owner.Instance, []cpconfig.FunctionConfig{{
		Name: "test", Chains: []cpconfig.FunctionChainConfig{{Weight: 1, Chain: cpconfig.ChainConfig{
			Name: "test", Modules: []cpconfig.ChainModuleConfig{{Type: "l3b", Name: "test"}, {Type: "forward", Name: "sink"}},
		}}},
	}}, options...))
	require.NoError(t, cpconfig.UpdatePipelines(owner.Instance, []cpconfig.PipelineConfig{{Name: "test", Functions: []string{"test"}}, {Name: "out"}}, options...))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "test", Weight: 1}}, Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{device}, options...))

	// Each source address is unique, so session pins cannot bypass
	// scheduling. The pool holds 1024 mbufs, so a round takes at most
	// 512 frames. The schedule value is the link counter low bits, and
	// every dispatched packet advances it, so this test tracks its own
	// position N in the 2048-value cycle with whole rounds only.
	const batchSize = 512
	var dispatched uint64
	frames := func(count uint64) [][]byte {
		result := make([][]byte, count)
		for index := range result {
			serial := dispatched + uint64(index) + 1
			payload := make([]byte, 8)
			binary.BigEndian.PutUint64(payload, serial)
			ipv4 := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP,
				SrcIP: net.IP{10, byte(serial >> 16), byte(serial >> 8), byte(serial)}, DstIP: net.IP{192, 0, 2, 100}}
			udp := &layers.UDP{SrcPort: 12345, DstPort: 80}
			require.NoError(t, udp.SetNetworkLayerForChecksum(ipv4))
			buffer := gopacket.NewSerializeBuffer()
			require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
				&layers.Ethernet{SrcMAC: net.HardwareAddr{0, 1, 2, 3, 4, 5}, DstMAC: net.HardwareAddr{6, 7, 8, 9, 10, 11}, EthernetType: layers.EthernetTypeIPv4}, ipv4, udp, gopacket.Payload(payload)))
			result[index] = buffer.Bytes()
		}
		return result
	}
	runRound := func() (int, int) {
		t.Helper()
		batch := frames(batchSize)
		before := nativeServiceCounts(t, owner.Instance, "ring")
		result, err := dataplane.Round(0, 0, batch...)
		require.NoError(t, err)
		after := nativeServiceCounts(t, owner.Instance, "ring")
		dispatched += batchSize
		require.EqualValues(t, batchSize, after["incoming"]-before["incoming"])
		require.Equal(t, before["filter_rejected"], after["filter_rejected"])
		require.Equal(t, before["real_disabled"], after["real_disabled"])
		dropped := after["ring_empty"] - before["ring_empty"]
		require.EqualValues(t, len(result.Drop), dropped)
		var accepted uint64
		for index := range 4 {
			name := fmt.Sprintf("real/%d", index)
			accepted += after[name] - before[name]
		}
		require.EqualValues(t, len(result.Output), accepted)
		if len(result.Output) == 0 {
			require.EqualValues(t, batchSize, dropped, "a round without output must drop everything")
			return 0, int(dropped)
		}
		seen := map[uint64]bool{}
		targets := 0
		for _, frame := range result.Output {
			packet := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
			udp, ok := packet.Layer(layers.LayerTypeUDP).(*layers.UDP)
			require.True(t, ok)
			require.Len(t, udp.Payload, 8)
			serial := binary.BigEndian.Uint64(udp.Payload)
			require.Greater(t, serial, dispatched-batchSize)
			require.LessOrEqual(t, serial, dispatched)
			require.False(t, seen[serial], "duplicate packet %d", serial)
			seen[serial] = true
			// The link counter drives the schedule value: its low bits at
			// this packet's dispatch equal the serial low bits. In the
			// band 1536..2047 a stable ring of either shape can only pick
			// real0 or real1; real2 or real3 proves mixed ring words.
			if value := serial & 2047; value >= 1536 {
				targets++
				destination := packet.NetworkLayer().NetworkFlow().Dst().String()
				require.True(t,
					destination == addresses[0].String() || destination == addresses[1].String(),
					"packet %d value %d selected forbidden destination %s", serial, value, destination,
				)
			}
		}
		require.EqualValues(t, batchSize, int(dropped)+len(seen), "accepted and dropped packets must account for the batch")
		return targets, int(dropped)
	}
	// alignPads spends whole rounds until the next round opens the
	// forbidden-mixture band; a boundary value in the last pad is checked
	// by runRound itself.
	alignPads := func() {
		t.Helper()
		for (dispatched+1)&2047 < 1536 {
			runRound()
		}
	}
	targetRound := func() (int, int) {
		t.Helper()
		alignPads()
		return runRound()
	}
	targetRound()
	targetRound()
	require.NoError(t, service.UpdateRing(nil))
	targetRound()
	require.NoError(t, service.UpdateRing(ringA))

	writerContext, cancelWriter := context.WithCancel(t.Context())
	finished := make(chan error, 1)
	var updates atomic.Uint64
	go func() {
		for index := range 1_000_000 {
			if writerContext.Err() != nil {
				finished <- nil
				return
			}
			ring := ringA
			if index%2 != 0 {
				ring = ringB
			}
			if err := service.UpdateRing(ring); err != nil {
				finished <- err
				return
			}
			updates.Add(1)
		}
		finished <- fmt.Errorf("writer reached its update bound before overlap was observed")
	}()
	defer func() { cancelWriter(); require.NoError(t, <-finished) }()
	witnesses, targetAccepts, totalDrops, rounds := 0, 0, 0, 0
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && rounds < 64 {
		targets, dropped := targetRound()
		targetAccepts += targets
		totalDrops += dropped
		rounds++
		if dropped > 0 && targets > 0 {
			witnesses++
		}
		if witnesses >= 2 && rounds >= 4 {
			break
		}
	}
	t.Logf("updates=%d rounds=%d witnesses=%d accepted-targets=%d drops=%d", updates.Load(), rounds, witnesses, targetAccepts, totalDrops)
	require.Positive(t, updates.Load())
	require.Positive(t, witnesses, "overlap not observed; this run is not protocol evidence")
	require.Positive(t, targetAccepts)
}
