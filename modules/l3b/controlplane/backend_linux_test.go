package l3b_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	controlplane "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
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

// Test_CreateServiceRequest_SessionIndexSizeNativeAdmission verifies that
// request validation admits exactly the session index sizes the native
// session table takes: an admitted size fails for lack of memory alone, a
// refused one before anything is allocated.
func Test_CreateServiceRequest_SessionIndexSizeNativeAdmission(t *testing.T) {
	_, owner, _ := newTestBackendFixture(t)
	t.Cleanup(nativetest.LeaveOnly(t, &owner.Agent.Agent.BlockAllocator))
	for _, tc := range []struct {
		name string
		size uint32
		want error
	}{
		{"default", 0, shmalloc.ErrNoMemory},
		{"minimum positive", 1, shmalloc.ErrNoMemory},
		{"minimum native size", 16, shmalloc.ErrNoMemory},
		{"non power of two", 1000, shmalloc.ErrNoMemory},
		{"maximum admitted", l3bpb.MaxSessionIndexSize, shmalloc.ErrNoMemory},
		{"above maximum", l3bpb.MaxSessionIndexSize + 1, statemap.ErrInvalidConfig},
		{"maximum uint32", math.MaxUint32, statemap.ErrInvalidConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table, err := objectshm.NewSessionTable(owner.Agent, "capacity", 1, tc.size, 0)
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, table)
			err = (&l3bpb.CreateServiceRequest{Service: &l3bpb.VirtualService{Name: "vs0", SessionIndexSize: tc.size}}).Validate()
			if errors.Is(tc.want, shmalloc.ErrNoMemory) {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// Test_L3BService_ExhaustedAgentPreservesPublication verifies that a request
// the arena of the agent cannot serve reaches the RPC as Internal and leaves
// the accepted state, the arena and the published generation as they were.
func Test_L3BService_ExhaustedAgentPreservesPublication(t *testing.T) {
	module := &l3bpb.ModuleConfig{Name: "test", DestinationFilterRules: []*l3bpb.DestinationFilterRule{{Service: "svc"}}}
	for _, tc := range []struct {
		name string
		call func(context.Context, *controlplane.L3BService) error
	}{
		{"create service", func(ctx context.Context, service *controlplane.L3BService) error {
			_, err := service.CreateService(ctx, &l3bpb.CreateServiceRequest{Service: serviceWithRealServer("new")})
			return err
		}},
		{"replace service", func(ctx context.Context, service *controlplane.L3BService) error {
			// The replacement differs from the published service, so a
			// snapshot kept from the refused call shows in the accepted view.
			replacement := serviceWithRealServer("svc")
			replacement.RealServers[0].DestinationAddress = []byte{192, 0, 2, 2}
			_, err := service.UpdateService(ctx, &l3bpb.UpdateServiceRequest{Service: replacement})
			return err
		}},
		{"replace module config", func(ctx context.Context, service *controlplane.L3BService) error {
			_, err := service.UpdateModuleConfig(ctx, &l3bpb.UpdateModuleConfigRequest{Config: &l3bpb.ModuleConfig{
				Name: "test", DestinationFilterRules: []*l3bpb.DestinationFilterRule{{Service: "svc"}, {Service: "svc"}},
			}})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, owner, harness := newTestBackendFixture(t)
			require.NoError(t, backend.CreateService(serviceWithRealServer("svc")))
			require.NoError(t, backend.UpdateModuleConfig(module))
			before, err := backend.GetService("svc")
			require.NoError(t, err)
			generation, capacity := harness.PublishedGeneration(), owner.BlockAllocatorFreeSize()

			restore := nativetest.LeaveOnly(t, &owner.Agent.Agent.BlockAllocator)
			err = tc.call(t.Context(), controlplane.NewL3BService(backend))
			restore()

			require.Equal(t, codes.Internal, status.Code(err))
			require.Equal(t, capacity, owner.BlockAllocatorFreeSize())
			require.Equal(t, generation, harness.PublishedGeneration())
			after, err := backend.GetService("svc")
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.Equal(t, []string{"svc"}, backend.ListServices())
			require.Equal(t, []string{"test"}, backend.ListModuleConfigs())
		})
	}
}
