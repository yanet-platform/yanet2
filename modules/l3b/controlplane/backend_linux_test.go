package l3b_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm/l3bobjecttest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Test_Backend_CreateService_RequiredCounterFailurePublishesNothing verifies
// that every allocation refusal preserves the registry and returns all memory.
func Test_Backend_CreateService_RequiredCounterFailurePublishesNothing(t *testing.T) {
	backend, owner, harness := newTestBackendFixture(t)
	request := serviceWithRealServer("svc")
	request.SessionIndexSize = 64
	nativetest.FailEachAllocation(t, &owner.Agent.Agent.BlockAllocator, func() error {
		generation := harness.PublishedGeneration(t)
		err := backend.CreateService(request)
		if err != nil {
			require.Empty(t, backend.ListServices())
			view, lookupErr := backend.GetService("svc")
			require.Nil(t, view)
			require.Equal(t, codes.NotFound, status.Code(lookupErr))
			require.Equal(t, generation, harness.PublishedGeneration(t))
			return err
		}
		view, err := backend.GetService("svc")
		require.NoError(t, err)
		require.Len(t, view.RealServers, 1)
		require.False(t, view.RealServers[0].Enabled)
		ring, err := l3bobjecttest.ReadRealRing(owner.Agent, "svc", 1000)
		require.NoError(t, err)
		require.Empty(t, ring)
		packets, bytes, err := l3bobjecttest.ReadServiceCounter(owner.Instance, "svc", "incoming")
		require.NoError(t, err)
		require.Zero(t, packets)
		require.Zero(t, bytes)
		return backend.DeleteService("svc")
	})
	require.NoError(t, backend.CreateService(request))
	require.NoError(t, backend.DeleteService("svc"))
}
