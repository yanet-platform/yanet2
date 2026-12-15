package guest_test

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

func checkRecoveredTarget(t *testing.T, parent context.Context, client pb.L3BServiceClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	row := op.VIPService{
		VIP:             netip.MustParseAddr("198.51.100.10"),
		Module:          "l3b_0",
		VirtualServices: []string{"l3b-svc"},
	}
	old, err := os.ReadFile("/run/l3b-activation")
	require.NoError(t, err)
	real, err := os.ReadFile("/run/l3b-real-id")
	require.NoError(t, err)
	clock := func() uint64 {
		ms, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		return ms
	}
	for {
		target, err := op.ReadServingTarget(ctx, client, row)
		if err == nil {
			require.Len(t, target.Services, 1)
			vs := target.Services[0]
			require.Equal(t, row.VirtualServices[0], vs.Ref.Name)
			require.Equal(t, pb.Scheduler_SCHEDULER_WLC, vs.Scheduler)
			require.NotEqual(t, old, vs.Activation)
			require.Len(t, vs.Reals, 1)
			require.Equal(t, real, vs.Reals[0].Incarnation)
			var until uint64
			until, err = op.CheckServing(ctx, client, target, clock)
			if err == nil {
				require.Greater(t, until, clock())
				require.Equal(t, row.Module, target.Module.Name)
				other, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: "tcp6"})
				require.NoError(t, err)
				require.Len(t, other.GetPage().GetReals(), 1)
				require.Equal(t, vs.Parent.Incarnation, other.Page.Parent.Incarnation)
				ids := fmt.Sprintf("%x %x %x %x %x\n", vs.Ref.Incarnation, vs.Reals[0].Incarnation, target.Module.Incarnation, other.Page.Vs.Incarnation, other.Page.Reals[0].Real.Incarnation)
				require.NoError(t, os.WriteFile("/run/l3b-quorum-ids", []byte(ids), 0600))
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no coherent recovered target: %v (last read: %v)", ctx.Err(), err)
		case <-time.After(20 * time.Millisecond):
		}
	}
}
