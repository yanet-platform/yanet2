package l3b_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Test_Backend_CreateService_AllocationFailurePublishesNothing verifies that
// repeated native refusals leave both the registry and accepted view unchanged.
func Test_Backend_CreateService_AllocationFailurePublishesNothing(t *testing.T) {
	backend, owner, harness := newTestBackendFixture(t)
	request := serviceWithRealServer("svc")
	request.SessionIndexSize = 64
	generation := harness.PublishedGeneration()
	for range 3 {
		restore := nativetest.LeaveOnly(t, &owner.Agent.Agent.BlockAllocator)
		capacity := owner.BlockAllocatorFreeSize()
		err := backend.CreateService(request)
		require.ErrorIs(t, err, shmalloc.ErrNoMemory)
		require.Equal(t, capacity, owner.BlockAllocatorFreeSize())
		restore()
		require.Empty(t, backend.ListServices())
		view, err := backend.GetService("svc")
		require.Nil(t, view)
		require.Equal(t, codes.NotFound, status.Code(err))
		require.Equal(t, generation, harness.PublishedGeneration())
	}
	require.NoError(t, backend.CreateService(request))
	view, err := backend.GetService("svc")
	require.NoError(t, err)
	require.False(t, view.RealServers[0].Enabled)
	require.NoError(t, backend.DeleteService("svc"))
}
