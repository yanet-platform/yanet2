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

// innerFrame builds an IPv4 UDP frame with the requested payload length.
func innerFrame(t *testing.T, payloadSize int) []byte {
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
		gopacket.Payload(bytes.Repeat([]byte{0xab}, payloadSize)),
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
	frame := innerFrame(t, 64)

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

// Test_NewDevice_PipelineExcludesDeviceDrops verifies that a rejected tunnel
// frame never counts against the pipeline, even when it drops the valid frames.
func Test_NewDevice_PipelineExcludesDeviceDrops(t *testing.T) {
	for _, tc := range []struct {
		name     string
		function string
		weight   uint64
		drops    bool
	}{
		{name: "empty pipeline passes both frames"},
		{name: "enabled chain passes both frames", function: "pass", weight: 1},
		{name: "disabled chain drops both frames", function: "disabled", drops: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, owner := newDataplane(t)
			if tc.function != "" {
				require.NoError(t, dataplane.UpdateFunction(cpconfig.FunctionConfig{
					Name: tc.function,
					Chains: []cpconfig.FunctionChainConfig{{
						Weight: tc.weight,
						Chain:  cpconfig.ChainConfig{Name: "wire"},
					}},
				}))
				require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{
					Name: "in", Functions: []string{tc.function},
				}))
			}
			publishTunnel(t, dataplane, owner)
			slot := deviceSlot(t, dataplane, "tun0")
			first, second := innerFrame(t, 48), innerFrame(t, 96)
			encapsulated, err := dataplane.RunStage(
				nativetest.Stage{Device: slot, Output: true}, first, second,
			)
			require.NoError(t, err)
			require.Len(t, encapsulated.Drop, 2)

			// The input terminal drops any frames the pipeline passes.
			rejected := innerFrame(t, 64)
			result, err := dataplane.RunStage(
				nativetest.Stage{Device: slot}, encapsulated.Drop[0], rejected, encapsulated.Drop[1],
			)
			require.NoError(t, err)
			require.Equal(t, [][]byte{rejected, first, second}, result.Drop)
			device := nativetest.ValueCounters(dataplane.Counters(t, []zone.CounterTag{
				{Key: "device", Value: "tun0"}, {Key: "kind", Value: "device"},
			}, nil))
			pipeline := nativetest.ValueCounters(dataplane.Counters(t, []zone.CounterTag{
				{Key: "device", Value: "tun0"}, {Key: "pipeline", Value: "in"}, {Key: "kind", Value: "pipeline"},
			}, nil))
			valid := []uint64{2, uint64(len(first) + len(second))}
			passed, dropped := valid, []uint64{0, 0}
			if tc.drops {
				passed, dropped = dropped, passed
			}
			require.Equal(t, []uint64{1 + dropped[0], uint64(len(rejected)) + dropped[1]}, device["input_drop"])
			require.Equal(t, valid, pipeline["input"])
			require.Equal(t, passed, pipeline["output"])
			require.Equal(t, dropped, pipeline["drop"])
			require.Equal(t, []uint64{0, 0}, pipeline["reschedule"])
		})
	}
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
