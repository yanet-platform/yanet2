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
)

// Test_Gateway_L3BRename verifies that an explicitly retired name releases
// its selector for a distinct new VS while the neighbour keeps its identity.
func Test_Gateway_L3BRename(t *testing.T) {
	fixture := newInventoryGateway(t)
	pass := func() error {
		fixture.config.Owner++
		return runInventoryFixture(fixture.ctx, fixture.config, fixture.client)
	}
	fixture.publish("A1", "B1")
	require.NoError(t, pass())
	old, neighbour := fixture.read("A1"), fixture.read("B1")
	fixture.health("A1")
	fixture.health("B1")
	module := fixture.check()
	_, err := fixture.client.UpdateModuleConfig(fixture.ctx, &pb.UpdateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: fixtureLinks(t, fixture.client)}, ExpectedToken: module.Token,
	})
	require.NoError(t, err)
	healthPipeline(t, fixture.dataplane)
	fixture.publish("A1replacement", "B1")
	_, err = fixture.client.RetireVirtualService(fixture.ctx, &pb.RetireVirtualServiceRequest{Name: "A1", ExpectedToken: fixture.read("A1").Accepted.Token})
	require.NoError(t, err)
	links := fixtureLinks(t, fixture.client)
	require.NoError(t, pass())
	checkAcceptedModule(t, fixture.client, &pb.ModuleConfig{
		Name: "test", Metadata: new("shared"), Services: links,
		Confirmed:    &pb.BindingList{Members: []*pb.ObjectRef{fixture.refs["B1"]}},
		ExcludedVips: [][]byte{{192, 0, 2, 20}},
	})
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
		return runInventoryFixture(fixture.ctx, fixture.config, probe)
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

func Test_Gateway_L3BReplacementRetry(t *testing.T) {
	f := newInventoryGateway(t)
	f.publish("A1", "B1")
	require.NoError(t, deletionPass(f.ctx, f, f.client))
	old := f.read("A1").Accepted
	_, err := f.client.RetireVirtualService(f.ctx, &pb.RetireVirtualServiceRequest{Name: "A1", ExpectedToken: old.Token})
	require.NoError(t, err)
	f.publish("A1", "A2", "B1")
	client := &delayedDelete{L3BServiceClient: f.client}
	require.Equal(t, codes.Unavailable, status.Code(deletionPass(f.ctx, f, client)))
	require.NotNil(t, client.deliver)
	require.NoError(t, deletionPass(f.ctx, f, client))
	require.Len(t, client.requests, 2)
	require.True(t, proto.Equal(client.requests[0], client.requests[1]))
	fresh := f.read("A1")
	require.NotEqual(t, old.Incarnation, fresh.Accepted.Incarnation)
	vs, _, _, err := pb.DecodeVirtualServiceExport(fresh.Chunk)
	require.NoError(t, err)
	require.Equal(t, "parent-A1", vs.Parent.Name)
	require.Equal(t, codes.Aborted, status.Code(client.deliver(f.ctx)))
	require.True(t, proto.Equal(fresh, f.read("A1")))
}

func Test_Gateway_L3BRetiredDesiredAgain(t *testing.T) {
	f := newInventoryGateway(t)
	pass := func() {
		f.config.Owner++
		require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	}
	f.publish("A1", "B1")
	pass()
	old := f.read("A1").Accepted
	f.health("A1")
	f.health("B1")
	module := f.check()
	_, err := f.client.UpdateModuleConfig(f.ctx, &pb.UpdateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: fixtureLinks(t, f.client)}, ExpectedToken: module.Token,
	})
	require.NoError(t, err)
	healthPipeline(t, f.dataplane)
	_, err = f.client.RetireVirtualService(f.ctx, &pb.RetireVirtualServiceRequest{Name: "A1", ExpectedToken: f.read("A1").Accepted.Token})
	require.NoError(t, err)
	links := fixtureLinks(t, f.client)
	f.publish("A1", "B1")
	pass()
	fresh := f.read("A1").Accepted
	require.NotEqual(t, old.Incarnation, fresh.Incarnation)
	pass()
	require.True(t, proto.Equal(fresh, f.read("A1").Accepted))
	checkAcceptedModule(t, f.client, &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: links,
		Confirmed: &pb.BindingList{Members: []*pb.ObjectRef{f.refs["B1"]}}, ExcludedVips: [][]byte{{192, 0, 2, 20}}})
}
