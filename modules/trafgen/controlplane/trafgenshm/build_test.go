package trafgenshm_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	trafgenfb "github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenfb/v1"
	"github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenshm"
)

// Test_Trafgen_AllocationBalance verifies that invalid input and successful
// teardown leave the agent with all of its original free space.
func Test_Trafgen_AllocationBalance(t *testing.T) {
	owner := nativetest.NewModuleAgent("trafgen", 1<<20)
	allocator := &owner.Agent.BlockAllocator
	before := shmalloc.FreeSize(allocator)
	owner.Instance.Dp.WorkerCount = 2
	_, err := trafgenshm.NewConfig(owner, "config", trafgenfb.SettingsT{Lengths: []uint32{65536}})
	require.ErrorIs(t, err, cpconfig.ErrInvalidInput)
	large := trafgenfb.SettingsT{Data: make([]byte, 2<<20), Lengths: make([]uint32, 64)}
	for idx := range large.Lengths {
		large.Lengths[idx] = 32768
	}
	_, err = trafgenshm.NewConfig(owner, "config", large)
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)

	require.Equal(t, before, shmalloc.FreeSize(allocator))
	module, err := trafgenshm.NewConfig(owner, "config", trafgenfb.SettingsT{RatePps: 1, Data: []byte{1, 2}, Lengths: []uint32{2}})
	require.NoError(t, err)
	require.NoError(t, trafgenshm.FreeConfig(module))
	require.Equal(t, before, shmalloc.FreeSize(allocator))
}
