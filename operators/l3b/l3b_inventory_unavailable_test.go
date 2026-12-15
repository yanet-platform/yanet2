//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

type unavailableReplacement struct {
	pb.L3BServiceClient
	recovered atomic.Bool
	failed    atomic.Int32
	created   atomic.Int32
}

func (m *unavailableReplacement) CreateVirtualService(ctx context.Context, request *pb.CreateVirtualServiceRequest, options ...grpc.CallOption) (*pb.CreateVirtualServiceResponse, error) {
	if request.GetVs().GetName() != "A3" {
		return m.L3BServiceClient.CreateVirtualService(ctx, request, options...)
	}
	if !m.recovered.Load() {
		m.failed.Add(1)
		return nil, status.Error(codes.Unavailable, "replacement creation unavailable before dispatch")
	}
	result, err := m.L3BServiceClient.CreateVirtualService(ctx, request, options...)
	if err == nil {
		m.created.Add(1)
	}
	return result, err
}

// Test_Gateway_L3BInventoryUnavailable verifies that a failed replacement
// leaves its whole VIP blocked without interrupting its neighbour's lease.
func Test_Gateway_L3BInventoryUnavailable(t *testing.T) {
	fixture := newInventoryGateway(t)
	via := &unavailableReplacement{L3BServiceClient: fixture.client}
	var blocked *pb.AcceptedVersion
	var renewals int
	recoverOnRenew := func() bool {
		t.Helper()
		if via.failed.Load() < 2 {
			return false
		}
		_, err := fixture.client.GetVirtualService(fixture.ctx, &pb.GetVirtualServiceRequest{Name: "A3"})
		require.Equal(t, codes.NotFound, status.Code(err))
		current := fixture.check("B1")
		if blocked == nil {
			blocked = current
		}
		require.True(t, proto.Equal(blocked, current))
		renewals++
		if renewals < 3 {
			return false
		}
		via.recovered.Store(true)
		return true
	}
	checkInventoryTransition(t, fixture, via, recoverOnRenew, "A1", "B1", "A3")
	require.Equal(t, 3, renewals)
	require.EqualValues(t, 1, via.created.Load())
}
