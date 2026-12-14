//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Gateway_L3BRename verifies that an explicitly retired name releases
// its selector for a distinct new VS while the neighbour keeps its identity.
func Test_Gateway_L3BRename(t *testing.T) {
	fixture := newInventoryGateway(t)
	pass := func() error {
		fixture.config.Owner++
		return op.RunInventoryFixture(fixture.ctx, fixture.config, fixture.client)
	}
	fixture.publish("A1", "B1")
	require.NoError(t, pass())
	old, neighbour := fixture.read("A1"), fixture.read("B1")
	fixture.health("A1")
	fixture.health("B1")
	module := fixture.check()
	_, err := fixture.client.UpdateModuleConfig(fixture.ctx, &pb.UpdateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Bindings: &pb.BindingList{
			Members: []*pb.ObjectRef{fixture.refs["A1"], fixture.refs["B1"]},
		}}, ExpectedToken: module.Token,
	})
	require.NoError(t, err)
	healthPipeline(t, fixture.dataplane)
	fixture.publish("A1replacement", "B1")
	require.NoError(t, pass())
	fixture.check("B1")
	_, err = fixture.client.GetVirtualService(fixture.ctx, &pb.GetVirtualServiceRequest{Name: "A1"})
	require.Equal(t, codes.NotFound, status.Code(err))
	next := fixture.read("A1replacement")
	require.NotEqual(t, old.Accepted.Incarnation, next.Accepted.Incarnation)
	require.True(t, proto.Equal(neighbour.Accepted, fixture.read("B1").Accepted))
	require.NoError(t, pass())
	require.True(t, proto.Equal(next.Accepted, fixture.read("A1replacement").Accepted))
}

type delayedParent struct {
	pb.L3BServiceClient
	late   *pb.CreateServiceRequest
	closed []byte
}

func (m *delayedParent) CreateService(ctx context.Context, request *pb.CreateServiceRequest, options ...grpc.CallOption) (*pb.CreateServiceResponse, error) {
	m.late = proto.CloneOf(request)
	return nil, status.Error(codes.Unavailable, "delayed create")
}

func (m *delayedParent) PrepareCreate(ctx context.Context, request *pb.PrepareCreateRequest, options ...grpc.CallOption) (*pb.PrepareCreateResponse, error) {
	result, err := m.L3BServiceClient.PrepareCreate(ctx, request, options...)
	if err == nil && request.ResolveIncarnation != nil && m.closed == nil {
		m.closed = result.ResolvedIncarnation
		return nil, status.Error(codes.Unavailable, "resolution reply lost")
	}
	return result, err
}

// Test_Gateway_L3BLateParent verifies that a new intent can retire a pending
// create even when the acknowledgement of the first resolution was lost.
func Test_Gateway_L3BLateParent(t *testing.T) {
	fixture := newInventoryGateway(t)
	probe := &delayedParent{L3BServiceClient: fixture.client}
	pass := func() error {
		fixture.config.Owner++
		return op.RunInventoryFixture(fixture.ctx, fixture.config, probe)
	}
	fixture.publish("A1", "B1")
	require.Error(t, pass())
	require.NotNil(t, probe.late)
	fixture.publish()
	require.Error(t, pass())
	require.Len(t, probe.closed, 32)
	require.NoError(t, pass())
	_, err := fixture.client.CreateService(fixture.ctx, probe.late)
	require.Equal(t, codes.Aborted, status.Code(err))
	_, err = fixture.client.GetService(fixture.ctx, &pb.GetServiceRequest{Name: probe.late.Name})
	require.Equal(t, codes.NotFound, status.Code(err))
}
