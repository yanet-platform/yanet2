//go:build linux && (amd64 || arm64)

package trafgenshm_test

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenshm"
)

// newDataplane returns a one-worker dataplane of the port port0 that loads
// the plain and trafgen devices, with the agent "owner" attached and the
// empty pipelines "in" and "out" published.
func newDataplane(t *testing.T) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain", "trafgen"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "owner", uint64(4*datasize.MB))
	require.NoError(t, err)
	err = cpconfig.UpdatePipelines(
		dataplane.Instance(),
		[]cpconfig.PipelineConfig{{Name: "in"}, {Name: "out"}},
		cpconfig.WithDelivery(dataplane.Deliver),
	)
	require.NoError(t, err)
	return dataplane, owner
}

// publishGenerator builds the generator replaying the frames at the rate
// and publishes it.
func publishGenerator(t *testing.T, dataplane *nativetest.Dataplane, owner *agent.Agent, frames [][]byte, ratePps uint64) *layout.CpDevice {
	t.Helper()
	replayed := trafgenshm.Frames{Data: bytes.Join(frames, nil)}
	for _, frame := range frames {
		replayed.Lengths = append(replayed.Lengths, uint32(len(frame)))
	}
	device, err := trafgenshm.NewDevice(owner, generator, replayed, ratePps)
	require.NoError(t, err)
	err = cpconfig.UpdateDevices(dataplane.Instance(), []*layout.CpDevice{device}, cpconfig.WithDelivery(dataplane.Deliver))
	require.NoError(t, err)
	return device
}

// udpFrame returns an Ethernet frame of an IPv4 UDP datagram to the port,
// which the dataplane parses.
func udpFrame(t *testing.T, port layers.UDPPort) []byte {
	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.IPv4(192, 0, 2, 1),
		DstIP:    net.IPv4(198, 51, 100, 1),
	}
	udp := &layers.UDP{SrcPort: 12345, DstPort: port}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02},
			DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01},
			EthernetType: layers.EthernetTypeIPv4,
		},
		ip,
		udp,
		gopacket.Payload(bytes.Repeat([]byte{0xab}, 64)),
	).Data()
}

// Test_NewDevice_DataplaneEmitsFrames verifies that the dataplane's
// trafgen device replays the frames Go wrote, in order, at the rate Go
// wrote.
//
// The first round anchors the device's pacing and emits nothing; two
// milliseconds later the bucket of a 1000 pps device on one worker pays
// for two packets. They enter the input pipeline, whose output an input
// entry drops.
func Test_NewDevice_DataplaneEmitsFrames(t *testing.T) {
	dataplane, owner := newDataplane(t)
	frames := [][]byte{udpFrame(t, 9), udpFrame(t, 7)}
	publishGenerator(t, dataplane, owner, frames, 1000)
	start := time.Unix(1_700_000_000, 0)

	require.NoError(t, dataplane.SetTime(start))
	anchored, err := dataplane.Round(0, 0)
	require.NoError(t, err)
	require.NoError(t, dataplane.SetTime(start.Add(2*time.Millisecond)))
	emitted, err := dataplane.Round(0, 0)
	require.NoError(t, err)

	require.Empty(t, anchored.Output)
	require.Empty(t, anchored.Drop)
	require.Empty(t, emitted.Output)
	require.Equal(t, frames, emitted.Drop)
}

// Test_FreeDevice_RefusesPublishedDevice verifies that a published
// trafgen device is refused as still referenced, untouched, and once
// deleted is freed, giving the agent back every byte.
func Test_FreeDevice_RefusesPublishedDevice(t *testing.T) {
	dataplane, owner := newDataplane(t)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	device := publishGenerator(t, dataplane, owner, [][]byte{udpFrame(t, 9)}, 1000)
	held := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	require.ErrorIs(t, trafgenshm.FreeDevice(device), cpconfig.ErrStillReferenced)
	require.Equal(t, held, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")

	require.NoError(t, cpconfig.DeleteDevice(dataplane.Instance(), "gen0", cpconfig.WithDelivery(dataplane.Deliver)))
	require.NoError(t, trafgenshm.FreeDevice(device))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}
