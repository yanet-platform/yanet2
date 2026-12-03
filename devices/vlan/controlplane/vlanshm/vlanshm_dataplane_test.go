//go:build linux && (amd64 || arm64)

package vlanshm_test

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
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanshm"
)

// newDataplane returns a one-worker dataplane of the port port0 that loads
// the plain and vlan devices, with the agent "owner" attached and the
// empty pipelines "in" and "out" published.
func newDataplane(t *testing.T) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain", "vlan"},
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

// publishVlan builds the vlan device of a name and vlan whose input runs
// the pipeline in and whose output runs out, and publishes it.
func publishVlan(t *testing.T, dataplane *nativetest.Dataplane, owner *agent.Agent, name string, vlan uint16) *layout.CpDevice {
	t.Helper()
	device, err := vlanshm.NewDevice(owner, cpconfig.DeviceConfig{
		Name:   name,
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	}, vlan)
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

// ethernetFrame returns an Ethernet frame of an IPv4 UDP datagram, tagged
// with the vlan when it is not zero.
//
// The payload keeps the frame past the Ethernet minimum, so the frame
// carries no padding a tag's room would move.
func ethernetFrame(t *testing.T, vlan uint16) []byte {
	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.IPv4(192, 0, 2, 1),
		DstIP:    net.IPv4(198, 51, 100, 1),
	}
	udp := &layers.UDP{SrcPort: 12345, DstPort: 9}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	payload := gopacket.Payload(bytes.Repeat([]byte{0xab}, 64))
	ethernet := &layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02},
		DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01},
		EthernetType: layers.EthernetTypeIPv4,
	}
	if vlan == 0 {
		return xpacket.LayersToPacket(t, ethernet, ip, udp, payload).Data()
	}
	ethernet.EthernetType = layers.EthernetTypeDot1Q
	tag := &layers.Dot1Q{VLANIdentifier: vlan, Type: layers.EthernetTypeIPv4}
	return xpacket.LayersToPacket(t, ethernet, tag, ip, udp, payload).Data()
}

// Test_NewDevice_DataplaneTagsOutput verifies that the dataplane's vlan
// device tags the packets its output entry runs with the vlan Go wrote,
// or strips their tag for vlan 0.
//
// The device backs no port, so its output ends in the drop list.
func Test_NewDevice_DataplaneTagsOutput(t *testing.T) {
	cases := []struct {
		name   string
		vlan   uint16
		frame  uint16
		tagged uint16
	}{
		{"untagged frame gets the tag", 100, 0, 100},
		{"tagged frame gets the tag in place of its own", 100, 7, 100},
		{"tagged frame loses its tag on vlan 0", 0, 7, 0},
		{"untagged frame stays untagged on vlan 0", 0, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, owner := newDataplane(t)
			publishVlan(t, dataplane, owner, "vlan0", tc.vlan)

			result, err := dataplane.RunStage(nativetest.Stage{
				Device: deviceSlot(t, dataplane, "vlan0"),
				Output: true,
			}, ethernetFrame(t, tc.frame))

			require.NoError(t, err)
			require.Equal(t, [][]byte{ethernetFrame(t, tc.tagged)}, result.Drop)
		})
	}
}

// Test_Vlan_ReadsPinnedGeneration verifies that the vlan of a vlan device
// is read from the generation a pin holds, and that no vlan is found
// under a name no vlan device of that generation has.
func Test_Vlan_ReadsPinnedGeneration(t *testing.T) {
	dataplane, owner := newDataplane(t)
	publishVlan(t, dataplane, owner, "vlan0", 100)
	pinned, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()

	publishVlan(t, dataplane, owner, "vlan0", 200)
	fresh, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer fresh.Release()

	vlan, ok := vlanshm.Vlan(pinned, "vlan0")
	require.True(t, ok)
	require.Equal(t, uint16(100), vlan, "the pinned generation's vlan")
	vlan, ok = vlanshm.Vlan(fresh, "vlan0")
	require.True(t, ok)
	require.Equal(t, uint16(200), vlan, "the republished vlan")
	_, ok = vlanshm.Vlan(fresh, "vlan1")
	require.False(t, ok, "an unpublished name")
	_, ok = vlanshm.Vlan(fresh, "port0")
	require.False(t, ok, "the name of a plain device")
}

// Test_FreeDevice_RefusesPublishedDevice verifies that a published vlan
// device is refused as still referenced, untouched, and once deleted is
// freed, giving the agent back every byte.
func Test_FreeDevice_RefusesPublishedDevice(t *testing.T) {
	dataplane, owner := newDataplane(t)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	device := publishVlan(t, dataplane, owner, "vlan0", 100)
	held := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	require.ErrorIs(t, vlanshm.FreeDevice(device), cpconfig.ErrStillReferenced)
	require.Equal(t, held, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")

	require.NoError(t, cpconfig.DeleteDevice(dataplane.Instance(), "vlan0", cpconfig.WithDelivery(dataplane.Deliver)))
	require.NoError(t, vlanshm.FreeDevice(device))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}

// Test_FreeDevice_FreesOnlyItsOwnDevice verifies that a plain and a vlan
// device of one agent, published in one generation, are both refused to
// free while it holds them, and that once it retires each type's free
// destroys its own device alone: the vlan free gives its bytes back and
// leaves the plain device whole for its own free, which gives back the
// rest.
func Test_FreeDevice_FreesOnlyItsOwnDevice(t *testing.T) {
	dataplane, owner := newDataplane(t)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	plain, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:  "d0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
	})
	require.NoError(t, err)
	tagged, err := vlanshm.NewDevice(owner, cpconfig.DeviceConfig{
		Name:  "v0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
	}, 100)
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateDevices(dataplane.Instance(), []*layout.CpDevice{plain, tagged}, deliver))

	require.ErrorIs(t, cpconfig.FreePlainDevice(plain), cpconfig.ErrStillReferenced)
	require.ErrorIs(t, vlanshm.FreeDevice(tagged), cpconfig.ErrStillReferenced)
	require.NoError(t, cpconfig.DeleteDevice(dataplane.Instance(), "d0", deliver))
	require.NoError(t, cpconfig.DeleteDevice(dataplane.Instance(), "v0", deliver))
	held := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	require.NoError(t, vlanshm.FreeDevice(tagged))

	require.Greater(t, shmalloc.FreeSize(&owner.Agent.BlockAllocator), held, "the vlan free gives its bytes back")
	require.Equal(t, "d0", shm.String(plain.Name[:]), "the plain device stays whole")
	require.NoError(t, cpconfig.FreePlainDevice(plain))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}
