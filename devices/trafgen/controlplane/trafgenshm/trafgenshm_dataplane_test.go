//go:build linux && (amd64 || arm64)

package trafgenshm_test

import (
	"bytes"
	"net"
	"slices"
	"testing"
	"time"
	"unsafe"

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

// pacingStart is the time, in nanoseconds, the pacing tests start at.
const pacingStart = uint64(time.Second)

// emitted returns how many frames a round of the first worker at the time,
// in nanoseconds, put out or dropped.
func emitted(t *testing.T, dataplane *nativetest.Dataplane, nanos uint64) int {
	t.Helper()
	require.NoError(t, dataplane.SetTime(time.Unix(0, int64(nanos))))
	result, err := dataplane.Round(0, 0)
	require.NoError(t, err)
	return len(result.Output) + len(result.Drop)
}

// generatorEntry returns the input entry of the generator in the context
// of the published generation the first worker runs.
//
// The entry lives as long as the generation does: the tests publish
// nothing after reading it.
func generatorEntry(t *testing.T, dataplane *nativetest.Dataplane) *layout.DeviceEntryEctx {
	t.Helper()
	pinned, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	devices := pinned.Devices()
	idx := slices.IndexFunc(devices, func(device zone.Device) bool { return device.Name == generator.Name })
	require.NotEqual(t, -1, idx, "the generator is published")
	context := unsafe.Slice(pinned.Gen.ConfigGenEctxs.Get(), pinned.Gen.ConfigGenEctxCount)[0].Get()
	device := unsafe.Slice(context.DevicePtrs.Get(), context.DeviceCount)[devices[idx].Index].Get()
	return device.InputPipelines.Get()
}

// Test_NewDevice_DataplaneRearmsEachRun verifies that the dataplane's
// generator re-arms its input entry on every run, for one packet interval
// from its own time, so it keeps sourcing frames without a forced poll.
//
// At 1000 pps on one worker one packet's credit takes a millisecond.
func Test_NewDevice_DataplaneRearmsEachRun(t *testing.T) {
	dataplane, owner := newDataplane(t)
	publishGenerator(t, dataplane, owner, [][]byte{udpFrame(t, 9)}, 1000)
	const interval = uint64(time.Millisecond)

	// The first run anchors the pacer and arms one interval ahead.
	emitted(t, dataplane, pacingStart)
	input := generatorEntry(t, dataplane)
	require.Equal(t, pacingStart+interval, input.DeadlineNs, "the generator arms one packet interval ahead")

	require.Equal(t, 2, emitted(t, dataplane, pacingStart+2*interval), "two intervals pay for two frames")
	require.Equal(t, pacingStart+3*interval, input.DeadlineNs, "the emitting run arms from its own time")
}

// Test_NewDevice_DataplaneRoundsIntervalUp verifies that a packet rate
// that does not divide a second rounds the wake-up up, so the wake that
// fires affords the packet it fires for.
//
// At 3 pps a packet costs a billion credit, which a truncated interval of
// 333333333 nanoseconds falls one short of.
func Test_NewDevice_DataplaneRoundsIntervalUp(t *testing.T) {
	dataplane, owner := newDataplane(t)
	publishGenerator(t, dataplane, owner, [][]byte{udpFrame(t, 9)}, 3)
	const interval = uint64(333333334)

	emitted(t, dataplane, pacingStart)
	input := generatorEntry(t, dataplane)
	require.Equal(t, pacingStart+interval, input.DeadlineNs, "the anchor arm rounds the interval up")

	require.Equal(t, 1, emitted(t, dataplane, pacingStart+interval), "the wake at the rounded arm affords one frame")
	require.Equal(t, pacingStart+2*interval-1, input.DeadlineNs, "the next arm counts the leftover credit")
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
