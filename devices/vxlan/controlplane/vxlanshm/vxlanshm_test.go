//go:build linux && (amd64 || arm64)

package vxlanshm_test

import (
	"net/netip"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanshm"
)

// ownerMemory is what the memory of a test's agent holds before its
// arena: a dataplane zone header whose device table names the device
// types, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Devices [2]layout.DpDevice
	Agent   layout.Agent
}

// newOwner returns an agent over a 1 MiB arena serving a dataplane that
// loads the device types, at most two, all in one block of Go memory that
// the relative pointers stay within.
func newOwner(deviceTypes ...string) *agent.Agent {
	backing := make([]byte, 1<<20)
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	for idx, name := range deviceTypes {
		shm.CopyString(memory.Devices[idx].Name[:], name)
	}
	memory.Dp.DeviceCount = uint64(len(deviceTypes))
	memory.Dp.DpDevices.Set(&memory.Devices[0])

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// vxlanOf returns the vxlan device a device header opens.
func vxlanOf(device *layout.CpDevice) *layout.CpDeviceVxlan {
	return (*layout.CpDeviceVxlan)(unsafe.Pointer(device))
}

// tunnel are the settings of the tunnel the tests' devices encapsulate
// into.
var tunnel = vxlanshm.Settings{
	VNI:     4242,
	DstPort: 4789,
	SrcMAC:  [6]byte{0x02, 0, 0, 0, 0, 0x01},
	DstMAC:  [6]byte{0x02, 0, 0, 0, 0, 0x02},
	SrcIP:   netip.MustParseAddr("10.0.0.1"),
	DstIP:   netip.MustParseAddr("10.0.0.2"),
}

// Test_NewDevice_RefusesInvalidInput verifies that a name its field cannot
// hold whole, a pipeline weighing past the bound and tunnel settings the
// device cannot carry are refused before the agent is touched.
//
// The owner has no agent, so any allocation from it would fault.
func Test_NewDevice_RefusesInvalidInput(t *testing.T) {
	valid := cpconfig.DeviceConfig{Name: "vxlan0"}
	with := func(change func(settings *vxlanshm.Settings)) vxlanshm.Settings {
		settings := tunnel
		change(&settings)
		return settings
	}
	cases := []struct {
		name     string
		config   cpconfig.DeviceConfig
		settings vxlanshm.Settings
		want     error
	}{
		{
			name:     "name without room for its terminator",
			config:   cpconfig.DeviceConfig{Name: strings.Repeat("n", len(layout.CpDevice{}.Name))},
			settings: tunnel,
			want:     cpconfig.ErrInvalidName,
		},
		{
			name: "pipeline past the weight bound",
			config: cpconfig.DeviceConfig{
				Name:  "vxlan0",
				Input: []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 65536}},
			},
			settings: tunnel,
			want:     cpconfig.ErrInvalidWeight,
		},
		{
			name:     "vni past 24 bits",
			config:   valid,
			settings: with(func(settings *vxlanshm.Settings) { settings.VNI = 1 << 24 }),
			want:     vxlanshm.ErrInvalidDevice,
		},
		{
			name:     "destination port zero",
			config:   valid,
			settings: with(func(settings *vxlanshm.Settings) { settings.DstPort = 0 }),
			want:     vxlanshm.ErrInvalidDevice,
		},
		{
			name:     "IPv6 source",
			config:   valid,
			settings: with(func(settings *vxlanshm.Settings) { settings.SrcIP = netip.MustParseAddr("2001:db8::1") }),
			want:     vxlanshm.ErrInvalidDevice,
		},
		{
			name:     "IPv6 destination",
			config:   valid,
			settings: with(func(settings *vxlanshm.Settings) { settings.DstIP = netip.MustParseAddr("2001:db8::2") }),
			want:     vxlanshm.ErrInvalidDevice,
		},
		{
			name:     "no source address",
			config:   valid,
			settings: with(func(settings *vxlanshm.Settings) { settings.SrcIP = netip.Addr{} }),
			want:     vxlanshm.ErrInvalidDevice,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := vxlanshm.NewDevice(&agent.Agent{}, tc.config, tc.settings)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewDevice_RefusesUnknownDeviceType verifies that a device for a
// dataplane that does not load the vxlan device is refused, giving the
// agent back its block.
func Test_NewDevice_RefusesUnknownDeviceType(t *testing.T) {
	owner := newOwner("plain")
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	_, err := vxlanshm.NewDevice(owner, cpconfig.DeviceConfig{Name: "vxlan0"}, tunnel)

	require.ErrorIs(t, err, cpconfig.ErrUnknownType)
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
	require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
}

// Test_NewDevice_WritesHeaderAndTunnel verifies that a vxlan device opens
// with a header naming the vxlan device type and its pipelines, and holds
// the tunnel as the dataplane reads it: the VNI and port in host order,
// the MACs as wire bytes and the addresses in network order.
func Test_NewDevice_WritesHeaderAndTunnel(t *testing.T) {
	owner := newOwner("plain", "vxlan")

	device, err := vxlanshm.NewDevice(owner, cpconfig.DeviceConfig{
		Name:   "vxlan0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 3}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	}, tunnel)

	require.NoError(t, err)
	require.Equal(t, "vxlan", shm.String(device.Type[:]))
	require.Equal(t, "vxlan0", shm.String(device.Name[:]))
	require.Equal(t, uint64(1), device.DpDeviceIdx, "the dataplane's vxlan device")
	require.Equal(t, uint64(3), device.InputPipelines.Get().Pipelines(1)[0].Weight)
	require.Equal(t, "out", shm.String(device.OutputPipelines.Get().Pipelines(1)[0].Name[:]))
	written := &vxlanOf(device).Tunnel
	require.Equal(t, uint32(4242), written.Vni)
	require.Equal(t, uint16(4789), written.DstPort)
	require.Zero(t, written.Pad)
	require.Equal(t, tunnel.SrcMAC, written.SrcMac)
	require.Equal(t, tunnel.DstMAC, written.DstMac)
	require.Equal(t, tunnel.SrcIP.As4(), *(*[4]byte)(unsafe.Pointer(&written.SrcIp)), "the source in network order")
	require.Equal(t, tunnel.DstIP.As4(), *(*[4]byte)(unsafe.Pointer(&written.DstIp)), "the destination in network order")
	require.NoError(t, vxlanshm.FreeDevice(device))
}

// Test_NewDevice_ExhaustionFreesEverything verifies that a build the
// agent's memory runs out for at any of its allocations fails as
// exhausted, gives the agent back every byte and unlinks the device's
// memory context, and that a built device's free does the same.
func Test_NewDevice_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner("plain", "vxlan")
	config := cpconfig.DeviceConfig{
		Name:   "vxlan0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	}

	failed := nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		device, err := vxlanshm.NewDevice(owner, config, tunnel)
		if err == nil {
			err = vxlanshm.FreeDevice(device)
			require.NoError(t, err)
		}
		require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
		return err
	})

	require.Positive(t, failed)
}
