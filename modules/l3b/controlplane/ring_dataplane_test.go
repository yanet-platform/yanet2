package l3b_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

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
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3B_RingGoWriterAndCReader verifies that with a Go writer replacing
// the ring under the C reader, every packet is forwarded once or dropped and
// none reaches a real that only mixed ring words select; the run counts only
// once replacement, drops and accepted packets were observed together.
func Test_L3B_RingGoWriterAndCReader(t *testing.T) {
	// Keep the writer runnable while the test waits for the C helper.
	if runtime.GOMAXPROCS(0) == 1 {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	}
	t.Setenv("YANET_DATAPLANE_UT_YIELD_ON_CLOCK", "1")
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
			EligibleUntilMs: ^uint64(0),
			Type:            objectshm.IPv4, DestinationAddress: address, SourceNet: xnetip.MustParseNetwork("198.51.100.0/24"),
		})
	}
	service, err := objectshm.NewVirtualService(owner, "ring", config, table)
	require.NoError(t, err)
	allowNativePackets(t, owner, service)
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
	// 512 frames. Only a coherent selection advances this worker's cursor.
	const batchSize = 512
	var dispatched, position uint64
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
	runRound := func(empty bool) (int, int) {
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
		reason, excluded := "selector_failure", "ring_empty"
		if empty {
			reason, excluded = excluded, reason
		}
		require.Equal(t, before[excluded], after[excluded])
		dropped := after[reason] - before[reason]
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
		seen := map[uint64]string{}
		targets := 0
		for _, frame := range result.Output {
			packet := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
			udp, ok := packet.Layer(layers.LayerTypeUDP).(*layers.UDP)
			require.True(t, ok)
			require.Len(t, udp.Payload, 8)
			serial := binary.BigEndian.Uint64(udp.Payload)
			require.Greater(t, serial, dispatched-batchSize)
			require.LessOrEqual(t, serial, dispatched)
			require.NotContains(t, seen, serial, "duplicate packet %d", serial)
			seen[serial] = packet.NetworkLayer().NetworkFlow().Dst().String()
		}
		for serial := dispatched - batchSize + 1; serial <= dispatched; serial++ {
			destination, ok := seen[serial]
			if !ok {
				continue
			}
			position++
			first, second := ringA[position%uint64(len(ringA))], ringB[position%uint64(len(ringB))]
			require.Contains(t, []string{addresses[first].String(), addresses[second].String()}, destination, "packet %d selection %d", serial, position)
			if first == 0 && second == 1 {
				targets++
			}
		}
		require.EqualValues(t, batchSize, int(dropped)+len(seen), "accepted and dropped packets must account for the batch")
		return targets, int(dropped)
	}
	runRound(false)
	runRound(false)
	checkSelectorFailures(t, dataplane, service, table, ringA, position)
	require.NoError(t, service.UpdateRing(nil))
	runRound(true)
	require.NoError(t, service.UpdateRing(ringA))
	// Start at the first mixed-word band: drops cannot advance the cursor.
	runRound(false)
	require.EqualValues(t, 1536, position)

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
	require.Eventually(t, func() bool { return updates.Load() >= 2 }, time.Second, time.Millisecond)
	witnesses, targetAccepts, totalDrops, rounds := 0, 0, 0, 0
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && rounds < 64 {
		targets, dropped := runRound(false)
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

// checkSelectorFailures injects one fault at a time before the concurrent writer starts.
func checkSelectorFailures(t *testing.T, dataplane *nativetest.Dataplane, service *objectshm.VirtualService, table *objectshm.SessionTable, indexes []uint32, position uint64) {
	t.Helper()
	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	positions, known := cpconfig.ModulePositions(generation, "l3b", "test")
	require.True(t, known)
	require.Len(t, positions, 1)
	value := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).VirtualService
	ring := &value.RealRing
	cursor := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object())).WorkerCursors.Get()
	require.NotNil(t, cursor)
	require.Positive(t, position)
	require.Equal(t, position, atomic.LoadUint64(cursor))
	type pair = [2]uint64
	read := func(t *testing.T) map[string]pair {
		t.Helper()
		counts := map[string]pair{}
		collect := func(prefix string, counters []zone.Counter) {
			for _, counter := range counters {
				for _, words := range counter.Values {
					if len(words) == 2 {
						counts[prefix+counter.Name] = pair{words[0], words[1]}
					}
				}
			}
		}
		module, err := generation.ModuleCounters(positions[0], nil)
		require.NoError(t, err)
		collect("module/", module)
		groups, err := generation.Counters([]zone.CounterTag{{Key: "object_name", Value: "ring"}, {Key: "kind", Value: "object"}})
		require.NoError(t, err)
		for _, group := range groups {
			collect("vs/", group.Counters)
		}
		return counts
	}
	for idx, tc := range []struct{ name, reason string }{
		{"empty", "ring_empty"},
		{"odd", "selector_failure"},
		{"invalid index", "selector_failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := read(t)
			for _, prefix := range []string{"module/", "vs/"} {
				require.Contains(t, want, prefix+"ring_empty")
				require.Contains(t, want, prefix+"selector_failure")
			}
			for server := range value.RealServerCount {
				require.Contains(t, want, fmt.Sprintf("vs/real/%d", server))
			}
			switch tc.name {
			case "empty":
				require.NoError(t, service.UpdateRing(nil))
				defer func() { require.NoError(t, service.UpdateRing(indexes)) }()
			case "odd":
				sequence := atomic.LoadUint32(&ring.Sequence)
				require.Zero(t, sequence&1)
				defer atomic.StoreUint32(&ring.Sequence, sequence+2)
				atomic.StoreUint32(&ring.Sequence, sequence+1)
			case "invalid index":
				// UpdateRing rejects invalid indexes, so alter just the next slot while idle.
				entries := unsafe.Slice(ring.ServerIndexes.Get(), atomic.LoadUint32(&ring.Count))
				slot := &entries[(position+1)%uint64(len(entries))]
				original := atomic.LoadUint32(slot)
				require.Less(t, original, value.RealServerCount)
				defer atomic.StoreUint32(slot, original)
				atomic.StoreUint32(slot, value.RealServerCount)
			}
			frame := nativeFrame(t, false, layers.IPProtocolUDP, "198.51.100.11", "192.0.2.100", uint16(20000+idx), 80)
			result, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Empty(t, result.Output)
			require.Equal(t, [][]byte{frame}, result.Drop)
			require.Equal(t, position, atomic.LoadUint64(cursor))
			for _, metric := range []string{"module/rx", "module/drop", "module/" + tc.reason, "vs/incoming", "vs/drop", "vs/" + tc.reason} {
				require.Contains(t, want, metric)
				previous := want[metric]
				want[metric] = pair{previous[0] + 1, previous[1] + uint64(len(frame))}
			}
			require.Equal(t, want, read(t))
		})
	}
}
