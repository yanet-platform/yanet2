//go:build linux && (amd64 || arm64)

package vxlanshm_test

import (
	"bytes"
	"net"
	"testing"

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
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanshm"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm/pdumptest"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// newDataplane returns a one-worker dataplane of the port port0 that loads
// the plain and vxlan devices, with the agent "owner" attached and the
// empty pipelines "in" and "out" published.
func newDataplane(t *testing.T) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain", "vxlan"},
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

// publishTunnel builds the vxlan device tun0 of the tests' tunnel whose
// input runs the pipeline in and whose output runs out, and publishes it.
func publishTunnel(t *testing.T, dataplane *nativetest.Dataplane, owner *agent.Agent) *layout.CpDevice {
	t.Helper()
	device, err := vxlanshm.NewDevice(owner, cpconfig.DeviceConfig{
		Name:   "tun0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	}, tunnel)
	require.NoError(t, err)
	err = cpconfig.UpdateDevices(dataplane.Instance(), []*layout.CpDevice{device}, cpconfig.WithDelivery(dataplane.Deliver))
	require.NoError(t, err)
	return device
}

// deviceSlot returns the registry slot of the published device of a name.
func deviceSlot(t *testing.T, dataplane *nativetest.Dataplane, name string) uint16 {
	t.Helper()
	pinned, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	for _, device := range pinned.Devices() {
		if device.Name == name {
			return uint16(device.Index)
		}
	}
	t.Fatalf("the published generation holds no device %q", name)
	return 0
}

// innerFrame returns an Ethernet frame of an IPv4 UDP datagram with a
// payload.
func innerFrame(t *testing.T) []byte {
	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.IPv4(192, 0, 2, 1),
		DstIP:    net.IPv4(198, 51, 100, 1),
	}
	udp := &layers.UDP{SrcPort: 12345, DstPort: 9}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 1, 0x02},
			DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 1, 0x01},
			EthernetType: layers.EthernetTypeIPv4,
		},
		ip,
		udp,
		gopacket.Payload(bytes.Repeat([]byte{0xab}, 64)),
	).Data()
}

// Test_NewDevice_DataplaneEncapsulatesOutput verifies that the
// dataplane's vxlan device encapsulates the packets its output entry runs
// into the tunnel Go wrote: outer MACs, addresses, port and VNI, the
// frame whole inside.
//
// The device backs no port, so its output ends in the drop list.
func Test_NewDevice_DataplaneEncapsulatesOutput(t *testing.T) {
	dataplane, owner := newDataplane(t)
	publishTunnel(t, dataplane, owner)
	frame := innerFrame(t)

	result, err := dataplane.RunStage(nativetest.Stage{Device: deviceSlot(t, dataplane, "tun0"), Output: true}, frame)

	require.NoError(t, err)
	require.Len(t, result.Drop, 1)
	packet := gopacket.NewPacket(result.Drop[0], layers.LayerTypeEthernet, gopacket.Default)
	ethernet := packet.Layer(layers.LayerTypeEthernet).(*layers.Ethernet)
	require.Equal(t, net.HardwareAddr(tunnel.SrcMAC[:]), ethernet.SrcMAC)
	require.Equal(t, net.HardwareAddr(tunnel.DstMAC[:]), ethernet.DstMAC)
	ip := packet.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
	require.Equal(t, tunnel.SrcIP.AsSlice(), []byte(ip.SrcIP.To4()))
	require.Equal(t, tunnel.DstIP.AsSlice(), []byte(ip.DstIP.To4()))
	udp := packet.Layer(layers.LayerTypeUDP).(*layers.UDP)
	require.Equal(t, layers.UDPPort(tunnel.DstPort), udp.DstPort)
	vxlan := packet.Layer(layers.LayerTypeVXLAN).(*layers.VXLAN)
	require.Equal(t, tunnel.VNI, vxlan.VNI)
	require.Equal(t, frame, vxlan.Payload, "the frame whole inside")
}

// Test_NewDevice_PipelineExcludesDeviceDrops verifies that a frame the tunnel
// rejects is charged to the device alone, while a frame that its only
// pipeline drops is charged to both.
func Test_NewDevice_PipelineExcludesDeviceDrops(t *testing.T) {
	dataplane, owner := newDataplane(t)
	// A chain of no weight makes the pipeline drop every frame it gets.
	require.NoError(t, dataplane.UpdateFunction(cpconfig.FunctionConfig{
		Name:   "disabled",
		Chains: []cpconfig.FunctionChainConfig{{Chain: cpconfig.ChainConfig{Name: "wire"}}},
	}))
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "in", Functions: []string{"disabled"}}))
	publishTunnel(t, dataplane, owner)
	slot := deviceSlot(t, dataplane, "tun0")
	frame := innerFrame(t)
	encapsulated, err := dataplane.RunStage(nativetest.Stage{Device: slot, Output: true}, frame)
	require.NoError(t, err)
	require.Len(t, encapsulated.Drop, 1)

	// The bare frame is no tunnel packet, so the device drops it itself.
	_, err = dataplane.RunStage(nativetest.Stage{Device: slot}, frame, encapsulated.Drop[0])

	require.NoError(t, err)
	device := nativetest.ValueCounters(dataplane.Counters(t, []zone.CounterTag{
		{Key: "device", Value: "tun0"}, {Key: "kind", Value: "device"},
	}, nil))
	pipeline := nativetest.ValueCounters(dataplane.Counters(t, []zone.CounterTag{
		{Key: "device", Value: "tun0"}, {Key: "pipeline", Value: "in"}, {Key: "kind", Value: "pipeline"},
	}, nil))
	size := uint64(len(frame))
	require.Equal(t, []uint64{2, 2 * size}, device["input_drop"])
	require.Equal(t, []uint64{1, size}, pipeline["drop"])
}

// Test_NewDevice_HidesItsDropsFromModules verifies that a module capturing
// drops sees none of the frames the tunnel itself rejected.
func Test_NewDevice_HidesItsDropsFromModules(t *testing.T) {
	capture := pdumptest.NewCapture(t, nativetest.Config{DeviceTypes: []string{"vxlan"}})
	ring := capture.NewRing("ring", 4096, ringshm.DefaultPublishBatch)
	capture.Publish(pdumpshm.Config{
		Program: pdumptest.AcceptAll,
		Mode:    uint32(layout.PdumpDrops),
		Snaplen: 512,
		Ring:    "ring",
	})
	device, err := vxlanshm.NewDevice(capture.Owner, cpconfig.DeviceConfig{
		Name:   "tun0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "capture", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "capture-output", Weight: 1}},
	}, tunnel)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(capture.Instance(), []*layout.CpDevice{device}, capture.Delivery()))
	readers, err := ring.OpenReaders()
	require.NoError(t, err)

	// A bare frame is no tunnel packet, so the device drops it itself.
	result, err := capture.RunStage(nativetest.Stage{Device: deviceSlot(t, capture.Dataplane, "tun0")}, innerFrame(t))

	require.NoError(t, err)
	require.Len(t, result.Drop, 1)
	require.Empty(t, readers[0].Read(1<<20))
}

// Test_FreeDevice_RefusesPublishedDevice verifies that a published vxlan
// device is refused as still referenced, untouched, and once deleted is
// freed, giving the agent back every byte.
func Test_FreeDevice_RefusesPublishedDevice(t *testing.T) {
	dataplane, owner := newDataplane(t)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	device := publishTunnel(t, dataplane, owner)
	held := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	require.ErrorIs(t, vxlanshm.FreeDevice(device), cpconfig.ErrStillReferenced)
	require.Equal(t, held, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")

	require.NoError(t, cpconfig.DeleteDevice(dataplane.Instance(), "tun0", cpconfig.WithDelivery(dataplane.Deliver)))
	require.NoError(t, vxlanshm.FreeDevice(device))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}
