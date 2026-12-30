package vlanshm_test

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	vlanfb "github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanfb/v1"
	"github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanshm"
)

// Test_VLAN_AllocationBalance verifies that rejected names, exhaustion and successful
// teardown all leave the agent with its original free space.
func Test_VLAN_AllocationBalance(t *testing.T) {
	owner := nativetest.NewModuleAgent("vlan", 1<<20)
	allocator := &owner.Agent.BlockAllocator
	before := shmalloc.FreeSize(allocator)
	_, err := vlanshm.NewConfig(owner, strings.Repeat("x", len(layout.CpModule{}.Name)+1), new(uint16(1)), nil)
	require.Error(t, err)
	require.Equal(t, before, shmalloc.FreeSize(allocator))
	restore := nativetest.LeaveOnly(t, allocator)
	_, err = vlanshm.NewConfig(owner, "tag", new(uint16(1)), nil)
	restore()
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	devices := []*vlanfb.DeviceTagT{{Device: "blue"}, {Device: "blue"}}
	_, err = vlanshm.NewConfig(owner, "tag", nil, devices)
	require.Error(t, err)
	require.Equal(t, before, shmalloc.FreeSize(allocator))
	devices[1].Device = "green"
	module, err := vlanshm.NewConfig(owner, "tag", new(uint16(0xb02a)), devices)
	require.NoError(t, err)
	require.Equal(t, uint16(0xb02a), (*layout.VlanModuleConfig)(unsafe.Pointer(module)).Tci)
	require.NoError(t, vlanshm.FreeConfig(module))
	require.Equal(t, before, shmalloc.FreeSize(allocator))
}
