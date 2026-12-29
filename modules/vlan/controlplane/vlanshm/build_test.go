package vlanshm_test

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanshm"
)

// Test_VLAN_AllocationBalance verifies that rejected names, exhaustion and successful
// teardown all leave the agent with its original free space.
func Test_VLAN_AllocationBalance(t *testing.T) {
	owner := nativetest.NewModuleAgent("vlan", 1<<20)
	allocator := &owner.Agent.BlockAllocator
	before := shmalloc.FreeSize(allocator)
	_, err := vlanshm.NewConfig(owner, strings.Repeat("x", len(layout.CpModule{}.Name)+1), 1)
	require.Error(t, err)
	require.Equal(t, before, shmalloc.FreeSize(allocator))
	restore := nativetest.LeaveOnly(t, allocator)
	_, err = vlanshm.NewConfig(owner, "tag", 1)
	restore()
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	module, err := vlanshm.NewConfig(owner, "tag", 0xb02a)
	require.NoError(t, err)
	require.Equal(t, uint16(0xb02a), (*layout.VlanModuleConfig)(unsafe.Pointer(module)).Tci)
	require.NoError(t, vlanshm.FreeConfig(module))
	require.Equal(t, before, shmalloc.FreeSize(allocator))
}
