//go:build linux && (amd64 || arm64)

package l3bobjectshm_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm"
)

// newDataplane returns an agent and a separate process reading its shared memory.
func newDataplane(t *testing.T) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Modules:     []string{"l3b"},
		DeviceTypes: []string{"plain"},
		Devices:     []string{"port0"},
		ObjectTypes: []string{l3bobjectshm.SessionTableObjectType, l3bobjectshm.VirtualServiceObjectType},
	})
	owner, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
	require.NoError(t, err)
	return dataplane, owner
}

// Test_SessionTable_Geometry verifies defaults, rounding and callback identity.
func Test_SessionTable_Geometry(t *testing.T) {
	_, owner := newDataplane(t)
	for _, workers := range []uint16{1, 2, 8} {
		for _, index := range []uint32{0, 1, 16, 1000, 65536} {
			before := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			table, err := l3bobjectshm.NewSessionTable(owner, "table", workers, index, 0)
			require.NoError(t, err)
			view := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
			layer := view.Table.Head.Get()
			require.NotNil(t, layer)
			require.True(t, layer.Next.IsNil())
			require.EqualValues(t, 20, layer.KeySize)
			require.EqualValues(t, 32, layer.ValueSize)
			require.Equal(t, workers, layer.WorkerCount)
			require.NotZero(t, layer.HashSeed)
			require.EqualValues(t, layout.FwmapHashFnv1a, layer.HashFnId)
			require.EqualValues(t, layout.FwmapKeyEqualDefault, layer.KeyEqualFnId)
			require.EqualValues(t, layout.FwmapCopyKeyDefault, layer.CopyKeyFnId)
			require.EqualValues(t, layout.FwmapUpdateValueDefault, layer.UpdateValueFnId)
			require.EqualValues(t, layout.FwmapPromoteValueKeepOld, layer.PromoteValueFnId)
			expected := max(index, 16)
			if index == 0 {
				expected = 65536
			}
			if index == 1000 {
				expected = 1024
			}
			require.Equal(t, expected, layer.IndexSize)
			require.EqualValues(t, 1024, layer.ExtraSize)
			require.NoError(t, table.Free())
			require.NoError(t, table.Free())
			require.Equal(t, before, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
		}
	}
}

// Test_SessionTable_Refusals verifies invalid inputs allocate nothing.
func Test_SessionTable_Refusals(t *testing.T) {
	_, owner := newDataplane(t)
	for _, tc := range []struct {
		Name    string
		Workers uint16
		Index   uint32
		Want    error
	}{
		{"zero workers", 0, 16, l3bobjectshm.ErrInvalidTable},
		{"index over maximum", 1, statemap.MaxIndexSize + 1, l3bobjectshm.ErrInvalidTable},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			before := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			table, err := l3bobjectshm.NewSessionTable(owner, "table", tc.Workers, tc.Index, 0)
			require.Nil(t, table)
			require.ErrorIs(t, err, tc.Want)
			require.Equal(t, before, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
		})
	}
	// The largest geometry is valid but must refuse allocation in this arena.
	table, err := l3bobjectshm.NewSessionTable(owner, "table", 1, statemap.MaxIndexSize, 0)
	require.Nil(t, table)
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
}

// Test_SessionTable_AllocationFailures verifies every partial layer unwinds.
func Test_SessionTable_AllocationFailures(t *testing.T) {
	_, owner := newDataplane(t)
	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		table, err := l3bobjectshm.NewSessionTable(owner, "table", 2, 64, 16)
		if err != nil {
			require.Nil(t, table)
			return err
		}
		return table.Free()
	})
}

// Test_SessionTable_PublishedLifetime verifies generations hold both objects
// until service-first deletion and the last read pin have completed.
func Test_SessionTable_PublishedLifetime(t *testing.T) {
	dataplane, owner := newDataplane(t)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	before := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	table, err := l3bobjectshm.NewSessionTable(owner, "svc", 1, 64, 16)
	require.NoError(t, err)
	service, err := l3bobjectshm.NewVirtualService(owner, "svc", table, l3bobjectshm.VirtualServiceConfig{})
	require.NoError(t, err)
	require.NoError(t, service.Publish(owner, delivery))
	generation, err := owner.Instance.Pin()
	require.NoError(t, err)
	require.ErrorIs(t, service.Free(), cpconfig.ErrStillReferenced)
	require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced)
	require.NoError(t, cpconfig.DeleteObject(owner.Instance, l3bobjectshm.VirtualServiceObjectType, "svc", delivery))
	require.NoError(t, cpconfig.DeleteObject(owner.Instance, l3bobjectshm.SessionTableObjectType, "svc", delivery))
	require.ErrorIs(t, service.Free(), cpconfig.ErrStillReferenced)
	require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced)
	generation.Release()
	require.NoError(t, service.Free())
	require.NoError(t, table.Free())
	require.Equal(t, before, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
}
