//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Gateway_L3BReaddedReal uses the current VS token with an obsolete real reference.
func Test_Gateway_L3BReaddedReal(t *testing.T) {
	fixture := newInventoryGateway(t)
	fixture.publish("A1", "B1")
	fixture.config.Owner = 1
	ctx, client := fixture.ctx, fixture.client
	require.NoError(t, op.RunInventoryFixture(ctx, fixture.config, client))
	page := fixture.read("A1")
	service, slots, states, err := pb.DecodeVirtualServiceExport(page.Chunk)
	require.NoError(t, err)
	require.Len(t, states, 2)
	members := service.Reals.Members
	old := states[1].Real
	require.True(t, proto.Equal(members[0].Key, old.Key))
	require.True(t, *states[1].AdminEnabled)
	require.EqualValues(t, 7, states[1].ConfiguredWeight)
	initial := page.Accepted.Incarnation
	replace := func() {
		t.Helper()
		result, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: page.Accepted.Token})
		require.NoError(t, err)
		require.Equal(t, initial, result.Accepted.Incarnation)
		require.NotEqual(t, page.Accepted.Token, result.Accepted.Token)
		page = fixture.read(service.Name)
		require.True(t, proto.Equal(result.Accepted, page.Accepted))
	}
	refuse := func(code codes.Code) {
		t.Helper()
		_, err := client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{Name: service.Name, ExpectedToken: page.Accepted.Token, Targets: []*pb.SetState{{Real: old, Enabled: new(true)}}})
		require.Equal(t, code, status.Code(err))
		_, err = client.UpdateRealServerWeight(ctx, &pb.UpdateRealServerWeightRequest{Name: service.Name, ExpectedToken: page.Accepted.Token, Targets: []*pb.SetWeight{{Real: old, Weight: new(uint32(9))}}})
		require.Equal(t, code, status.Code(err))
		still := fixture.read(service.Name)
		require.True(t, proto.Equal(page.Accepted, still.Accepted))
		require.Equal(t, page.Chunk, still.Chunk)
	}
	service.Reals.Members = members[1:]
	replace()
	refuse(codes.NotFound)
	service.Reals.Members = members
	members[0].InitialWeight = nil
	replace()
	refuse(codes.Aborted)
	_, capacity, fresh, err := pb.DecodeVirtualServiceExport(page.Chunk)
	require.NoError(t, err)
	require.Equal(t, slots, capacity)
	require.Len(t, fresh, 2)
	require.True(t, proto.Equal(states[0].Real, fresh[0].Real))
	require.True(t, proto.Equal(old.Key, fresh[1].Real.Key))
	require.NotEqual(t, old.Incarnation, fresh[1].Real.Incarnation)
	require.False(t, *fresh[1].AdminEnabled)
	require.EqualValues(t, 1, fresh[1].ConfiguredWeight)
	result, err := client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{Name: service.Name, ExpectedToken: page.Accepted.Token, Targets: []*pb.SetState{{Real: fresh[1].Real, Enabled: new(true)}}})
	require.NoError(t, err)
	require.NotEqual(t, page.Accepted.Token, result.Accepted.Token)
	page = fixture.read(service.Name)
	require.True(t, proto.Equal(result.Accepted, page.Accepted))
	_, _, enabled, err := pb.DecodeVirtualServiceExport(page.Chunk)
	require.NoError(t, err)
	require.True(t, *enabled[1].AdminEnabled)
	refuse(codes.Aborted)
}
