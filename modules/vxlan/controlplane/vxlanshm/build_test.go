package vxlanshm_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	vxlanfb "github.com/yanet-platform/yanet2/modules/vxlan/controlplane/vxlanfb/v1"
	"github.com/yanet-platform/yanet2/modules/vxlan/controlplane/vxlanshm"
)

// Test_Vxlan_AllocationBalance verifies that invalid input and successful
// teardown leave the agent with all of its original free space.
func Test_Vxlan_AllocationBalance(t *testing.T) {
	owner := nativetest.NewModuleAgent("vxlan", 1<<20)
	allocator := &owner.Agent.BlockAllocator
	before := shmalloc.FreeSize(allocator)
	for _, invalid := range []vxlanfb.SettingsT{
		{DstPort: 0}, {DstPort: 4789, Vni: 1 << 24}, {DstPort: 4789, Encapsulate: true},
		{DstPort: 4789, Encapsulate: true, SrcIp: "::1"}, {DstPort: 4789, Encapsulate: true, SrcIp: "192.0.2.1", SrcMac: "00:01:02:03:04:05:06:07"},
	} {
		_, err := vxlanshm.NewConfig(owner, "config", invalid)
		require.ErrorIs(t, err, cpconfig.ErrInvalidInput)
	}

	require.Equal(t, before, shmalloc.FreeSize(allocator))
	module, err := vxlanshm.NewConfig(owner, "config", vxlanfb.SettingsT{Vni: 1, DstPort: 4789})
	require.NoError(t, err)
	require.NoError(t, vxlanshm.FreeConfig(module))
	require.Equal(t, before, shmalloc.FreeSize(allocator))
}
