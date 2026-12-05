package counters_test

import (
	"net"
	"slices"
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_DeviceCounters_NameReadSpansEveryWorker verifies that a named counter
// reports the packets and bytes received by each worker in worker order.
func Test_DeviceCounters_NameReadSpansEveryWorker(t *testing.T) {
	const workerCount = 4
	reader, dataplane := installQuerySurface(t, workerCount)
	frame := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2},
			EthernetType: layers.EthernetTypeIPv4,
		},
		&layers.IPv4{
			Version: 4, TTL: 64, Protocol: layers.IPProtocolICMPv4,
			SrcIP: net.IPv4(192, 0, 2, 1), DstIP: net.IPv4(192, 0, 2, 2),
		},
		&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)},
	).Data()
	want := make([][]uint64, workerCount)
	for worker := range workerCount {
		packets := worker + 1
		_, err := dataplane.Round(worker, 0, slices.Repeat([][]byte{frame}, packets)...)
		require.NoError(t, err)
		want[worker] = []uint64{uint64(packets), uint64(packets * len(frame))}
	}

	groups, err := reader.CountersByTags([]zone.CounterTag{
		{Key: "device", Value: "port0"},
		{Key: "kind", Value: "device"},
	}, []string{"input_rx"})
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, []zone.Counter{{Name: "input_rx", Values: want}}, groups[0].Counters)
}

// Test_DeviceCounters_UnknownNameIsEmpty verifies that the native snapshot
// is empty when no storage carries the requested device name.
func Test_DeviceCounters_UnknownNameIsEmpty(t *testing.T) {
	reader, _ := installQuerySurface(t, 2)
	groups, err := reader.CountersByTags([]zone.CounterTag{
		{Key: "device", Value: "no-such-device"},
		{Key: "kind", Value: "device"},
	}, nil)
	require.NoError(t, err)
	require.Empty(t, groups)
}
