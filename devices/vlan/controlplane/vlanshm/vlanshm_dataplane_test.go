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

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanshm"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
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
	return publishVlanInto(t, dataplane, owner, name, vlan, "out")
}

// publishVlanInto builds the vlan device of a name and vlan whose input
// runs the pipeline in and whose output runs the given pipeline, and
// publishes it.
func publishVlanInto(t *testing.T, dataplane *nativetest.Dataplane, owner *agent.Agent, name string, vlan uint16, output string) *layout.CpDevice {
	t.Helper()
	device, err := vlanshm.NewDevice(owner, cpconfig.DeviceConfig{
		Name:   name,
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: output, Weight: 1}},
	}, vlan)
	require.NoError(t, err)
	err = cpconfig.UpdateDevices(dataplane.Instance(), []*layout.CpDevice{device}, cpconfig.WithDelivery(dataplane.Deliver))
	require.NoError(t, err)
	return device
}

// newVlanClassifyingDataplane returns a one-worker dataplane of the port
// port0 that loads the plain and vlan devices and the forward module,
// with the agent "owner" attached, the empty pipelines "in" and
// "port-out" and the pipeline "by-vlan" published.
//
// The pipeline "by-vlan" sends a packet to the output of port0 when its
// VLAN id is the given one. Every other finishes the entry of the vlan
// device, which backs no port, and lands on the drop list, so the frames
// a stage puts out are the ones that left a device entry reporting that
// id.
func newVlanClassifyingDataplane(t *testing.T, vlan uint16) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		Modules:     []string{"forward"},
		DeviceTypes: []string{"plain", "vlan"},
	})
	owner := dataplane.AttachAgent(t, "owner", uint64(16*datasize.MB))
	deliver := cpconfig.WithDelivery(dataplane.Deliver)

	_, err := forward.NewBackend(owner, deliver).Update("by-vlan", forward.RuleSet{
		Compiled: []forwardshm.ForwardRule{{
			Target:     "port0",
			Mode:       forwardshm.ModeOut,
			Counter:    "by_vlan",
			VlanRanges: filter.VlanRanges{{From: vlan, To: vlan}},
		}},
	})
	require.NoError(t, err)

	dataplane.WireChain(t, "by-vlan", "by-vlan-func", []cpconfig.ChainModuleConfig{
		{Type: "forward", Name: "by-vlan"},
	})
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "in"}))
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "port-out"}))
	// The harness topology holds the name of port0 alone, and the
	// pipeline sends its packets to the output of the device of that
	// name: the device is published here, with an empty output pipeline.
	dataplane.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "port-out", Weight: 1}},
	})
	return dataplane, owner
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

// taggedFrame returns an Ethernet frame of an IPv4 UDP datagram carrying
// the 802.1Q tags of the given control identifiers, outermost first.
//
// The payload keeps the frame past the Ethernet minimum, so the frame
// carries no padding a tag's room would move.
func taggedFrame(t *testing.T, tcis ...uint16) []byte {
	t.Helper()
	ethernet := &layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02},
		DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01},
		EthernetType: layers.EthernetTypeIPv4,
	}
	stack := []gopacket.SerializableLayer{ethernet}
	for idx, tci := range tcis {
		etherType := layers.EthernetTypeIPv4
		if idx+1 < len(tcis) {
			etherType = layers.EthernetTypeDot1Q
		}
		stack = append(stack, &layers.Dot1Q{
			Priority:       uint8(tci >> 13),
			DropEligible:   tci&0x1000 != 0,
			VLANIdentifier: tci & 0x0fff,
			Type:           etherType,
		})
	}
	if len(tcis) != 0 {
		ethernet.EthernetType = layers.EthernetTypeDot1Q
	}
	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.IPv4(192, 0, 2, 1),
		DstIP:    net.IPv4(198, 51, 100, 1),
	}
	udp := &layers.UDP{SrcPort: 12345, DstPort: 9}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	stack = append(stack, ip, udp, gopacket.Payload(bytes.Repeat([]byte{0xab}, 64)))
	return xpacket.LayersToPacket(t, stack...).Data()
}

// ethernetFrame returns an Ethernet frame of an IPv4 UDP datagram, tagged
// with the vlan when it is not zero.
func ethernetFrame(t *testing.T, vlan uint16) []byte {
	t.Helper()
	if vlan == 0 {
		return taggedFrame(t)
	}
	return taggedFrame(t, vlan)
}

// Lengths of an Ethernet header and of an 802.1Q tag.
const (
	etherHeaderLen = 14
	tagLen         = 4
)

// innerTagFrame returns the double-tagged Ethernet frame of an IPv4 UDP
// datagram cut to the given count of bytes of its inner tag: fewer than
// a whole tag, the frame announces a second tag it does not carry whole;
// a whole one, the frame ends with that tag.
func innerTagFrame(t *testing.T, innerBytes int) []byte {
	t.Helper()
	return taggedFrame(t, 0x0abc, 0x5bcd)[:etherHeaderLen+tagLen+innerBytes]
}

// strippedTag returns the frame without the tag that follows its Ethernet
// header.
func strippedTag(frame []byte) []byte {
	stripped := make([]byte, 0, len(frame)-tagLen)
	stripped = append(stripped, frame[:etherHeaderLen]...)
	return append(stripped, frame[etherHeaderLen+tagLen:]...)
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

// Test_NewDevice_DataplaneOutputReportsCarriedVlan verifies that a frame
// leaving the output entry of a vlan device is classified downstream by
// the VLAN id it carries there, not by the one it arrived with.
//
// The output pipeline of the published device forwards a packet out of
// port0 when its VLAN id is the case's and lets every other fall to the
// drop list, so the list a frame leaves on shows the id the device
// reported: none after its only tag is stripped or once the frame is left
// announcing a tag it does not carry whole, the inner id of a
// double-tagged frame whether or not anything follows that tag, and the
// device's own 12-bit id after a retag or an injected tag.
func Test_NewDevice_DataplaneOutputReportsCarriedVlan(t *testing.T) {
	// The frames cut two and three bytes into their inner tag, and
	// ending with that tag.
	cutTwo := innerTagFrame(t, 2)
	cutThree := innerTagFrame(t, 3)
	wholeTag := innerTagFrame(t, tagLen)
	cases := []struct {
		name string
		// The tag the device is configured for.
		device uint16
		// The frame the device receives.
		frame []byte
		// The VLAN id the output pipeline forwards.
		vlan uint16
		// The frame the device leaves.
		emitted []byte
		// Whether the pipeline lets the frame fall to the drop list:
		// it is asked for an id the device must no longer report.
		dropped bool
	}{
		{
			name:    "stripped frame reports no vlan",
			frame:   taggedFrame(t, 7),
			vlan:    0,
			emitted: taggedFrame(t),
		},
		{
			name:    "stripped frame is not forwarded under its removed vlan",
			frame:   taggedFrame(t, 7),
			vlan:    7,
			emitted: taggedFrame(t),
			dropped: true,
		},
		{
			name:    "double-tagged frame reports its inner vlan",
			frame:   taggedFrame(t, 0x0abc, 0x5bcd),
			vlan:    0xbcd,
			emitted: taggedFrame(t, 0x5bcd),
		},
		{
			name:    "retagged frame reports the device vlan",
			device:  100,
			frame:   taggedFrame(t, 7),
			vlan:    100,
			emitted: taggedFrame(t, 100),
		},
		{
			name:    "retagged frame is not forwarded under its previous vlan",
			device:  100,
			frame:   taggedFrame(t, 7),
			vlan:    7,
			emitted: taggedFrame(t, 100),
			dropped: true,
		},
		{
			name:    "injected tag reports the device vlan",
			device:  100,
			frame:   taggedFrame(t),
			vlan:    100,
			emitted: taggedFrame(t, 100),
		},
		{
			name:    "a device vlan above 12 bits reports its 12 bits",
			device:  0x1000 | 0xabc,
			frame:   taggedFrame(t),
			vlan:    0xabc,
			emitted: taggedFrame(t, 0x1000|0xabc),
		},
		{
			name:    "a retagged frame reports the 12 bits of a device vlan above them",
			device:  0x1000 | 0xabc,
			frame:   taggedFrame(t, 7),
			vlan:    0xabc,
			emitted: taggedFrame(t, 0x1000|0xabc),
		},
		{
			name:    "a frame left announcing a tag cut to two bytes reports no vlan",
			frame:   cutTwo,
			vlan:    0,
			emitted: strippedTag(cutTwo),
		},
		{
			name:    "a frame left announcing a tag cut to two bytes is not forwarded under the cut id",
			frame:   cutTwo,
			vlan:    0xbcd,
			emitted: strippedTag(cutTwo),
			dropped: true,
		},
		{
			name:    "a frame left announcing a tag cut to three bytes reports no vlan",
			frame:   cutThree,
			vlan:    0,
			emitted: strippedTag(cutThree),
		},
		{
			name:    "a frame left ending with a whole tag reports that tag's vlan",
			frame:   wholeTag,
			vlan:    0xbcd,
			emitted: strippedTag(wholeTag),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, owner := newVlanClassifyingDataplane(t, tc.vlan)
			publishVlanInto(t, dataplane, owner, "vlan0", tc.device, "by-vlan")

			result, err := dataplane.RunStage(nativetest.Stage{
				Device: deviceSlot(t, dataplane, "vlan0"),
				Output: true,
			}, tc.frame)
			require.NoError(t, err)

			if tc.dropped {
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{tc.emitted}, result.Drop)
				return
			}
			require.Equal(t, [][]byte{tc.emitted}, result.Output)
			require.Empty(t, result.Drop)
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
