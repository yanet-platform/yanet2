//go:build linux && (amd64 || arm64)

package vlanshm_test

import (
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
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanshm"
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

// vlanOf returns the vlan device a device header opens.
func vlanOf(device *layout.CpDevice) *layout.CpDeviceVlan {
	return (*layout.CpDeviceVlan)(unsafe.Pointer(device))
}

// Test_NewDevice_RefusesInvalidInput verifies that a name its field cannot
// hold whole and a pipeline weighing past the bound are refused before the
// agent is touched.
//
// The owner has no agent, so any allocation from it would fault.
func Test_NewDevice_RefusesInvalidInput(t *testing.T) {
	cases := []struct {
		name   string
		config cpconfig.DeviceConfig
		want   error
	}{
		{
			name:   "name without room for its terminator",
			config: cpconfig.DeviceConfig{Name: strings.Repeat("n", len(layout.CpDevice{}.Name))},
			want:   cpconfig.ErrInvalidName,
		},
		{
			name: "pipeline name with an inner NUL",
			config: cpconfig.DeviceConfig{
				Name:  "vlan0",
				Input: []cpconfig.DevicePipelineConfig{{Name: "drop\x00other", Weight: 1}},
			},
			want: cpconfig.ErrInvalidName,
		},
		{
			name: "pipeline past the weight bound",
			config: cpconfig.DeviceConfig{
				Name:   "vlan0",
				Output: []cpconfig.DevicePipelineConfig{{Name: "drop", Weight: 65536}},
			},
			want: cpconfig.ErrInvalidWeight,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := vlanshm.NewDevice(&agent.Agent{}, tc.config, 100)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewDevice_RefusesUnknownDeviceType verifies that a device for a
// dataplane that does not load the vlan device is refused, giving the
// agent back its block.
func Test_NewDevice_RefusesUnknownDeviceType(t *testing.T) {
	owner := newOwner("plain")
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	_, err := vlanshm.NewDevice(owner, cpconfig.DeviceConfig{Name: "vlan0"}, 100)

	require.ErrorIs(t, err, cpconfig.ErrUnknownType)
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
	require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
}

// Test_NewDevice_WritesHeaderAndVlan verifies that a vlan device opens
// with a header naming the vlan device type and its pipelines, and holds
// the vlan as given, 0 for untagged.
func Test_NewDevice_WritesHeaderAndVlan(t *testing.T) {
	cases := []struct {
		name string
		vlan uint16
	}{
		{"untagged", 0},
		{"tagged", 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner("plain", "vlan")

			device, err := vlanshm.NewDevice(owner, cpconfig.DeviceConfig{
				Name:   "vlan0",
				Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 3}},
				Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
			}, tc.vlan)

			require.NoError(t, err)
			require.Equal(t, "vlan", shm.String(device.Type[:]))
			require.Equal(t, "vlan0", shm.String(device.Name[:]))
			require.Equal(t, uint64(1), device.DpDeviceIdx, "the dataplane's vlan device")
			input := device.InputPipelines.Get().Pipelines(1)
			require.Equal(t, "in", shm.String(input[0].Name[:]))
			require.Equal(t, uint64(3), input[0].Weight)
			require.Equal(t, "out", shm.String(device.OutputPipelines.Get().Pipelines(1)[0].Name[:]))
			require.Equal(t, tc.vlan, vlanOf(device).Vlan)
			require.NoError(t, vlanshm.FreeDevice(device))
		})
	}
}

// Test_NewDevice_ExhaustionFreesEverything verifies that a build the
// agent's memory runs out for at any of its allocations fails as
// exhausted, gives the agent back every byte and unlinks the device's
// memory context, and that a built device's free does the same.
func Test_NewDevice_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner("plain", "vlan")
	config := cpconfig.DeviceConfig{
		Name:   "vlan0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	}

	failed := nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		device, err := vlanshm.NewDevice(owner, config, 100)
		if err == nil {
			err = vlanshm.FreeDevice(device)
			require.NoError(t, err)
		}
		require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
		return err
	})

	require.Positive(t, failed)
}
