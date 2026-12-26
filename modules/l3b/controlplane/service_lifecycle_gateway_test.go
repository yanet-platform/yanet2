//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

func Test_L3BModule_ServiceLifecycleThroughGateway(t *testing.T) {
	_, client := sessionGateway(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		require.NotEmpty(t, grant.GetPermit())
		return grant.Permit
	}
	const name = "parent"
	create := func() *pb.AcceptedVersion {
		t.Helper()
		result, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"},
			Name:   name,
			Permit: prepare(pb.Kind_KIND_SERVICE, name),
		})
		require.NoError(t, err)
		require.NoError(t, result.GetAccepted().Validate())
		return result.Accepted
	}
	read := func() *pb.AcceptedVersion {
		t.Helper()
		result, err := client.GetService(ctx, &pb.GetServiceRequest{Name: name})
		require.NoError(t, err)
		p := result.GetPage()
		require.True(t, p.GetComplete())
		require.Empty(t, p.NextCursor)
		require.Zero(t, p.Offset)
		require.EqualValues(t, len(p.Chunk), p.TotalBytes)
		require.EqualValues(t, 2, p.EncodingVersion)
		got, err := pb.DecodeServiceExport(p.Chunk)
		require.NoError(t, err)
		require.Equal(t, name, got)
		return p.Accepted
	}
	remove := func(token []byte, want codes.Code) {
		t.Helper()
		_, err := client.DeleteService(ctx, &pb.DeleteServiceRequest{Name: name, ExpectedToken: token})
		require.Equal(t, want, status.Code(err), "%v", err)
	}
	unused := prepare(pb.Kind_KIND_SERVICE, name)
	parent := create()
	require.True(t, proto.Equal(parent, read()))
	_, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: name})
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	vs, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	vs.Parent = &pb.ObjectRef{Name: name, Incarnation: parent.Incarnation}
	vs.MaxSessionSlots = new(uint32(1024))
	list := func() []*pb.ObjectRef {
		t.Helper()
		result, err := client.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: vs.Parent, Limit: 1})
		require.NoError(t, err)
		require.True(t, result.GetPage().GetComplete())
		require.Empty(t, result.Page.NextCursor)
		return result.Page.References()
	}
	require.Empty(t, list())
	// An O02 enrollment can occur after an empty O05 without changing the Service token.
	child := &pb.CreateVirtualServiceRequest{
		Vs:                  vs,
		Permit:              prepare(pb.Kind_KIND_VIRTUAL_SERVICE, vs.Name),
		InitialSessionSlots: new(uint32(64)),
	}
	created, err := client.CreateVirtualService(ctx, child)
	require.NoError(t, err)
	members := list()
	require.Len(t, members, 1)
	require.Equal(t, vs.Name, members[0].Name)
	require.Equal(t, created.GetAccepted().GetIncarnation(), members[0].Incarnation)
	require.True(t, proto.Equal(parent, read()))
	remove([]byte("stale"), codes.Aborted)
	remove(parent.Token, codes.FailedPrecondition)
	before, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: vs.Name})
	require.NoError(t, err)
	require.True(t, before.GetPage().GetComplete())
	next, _, states, err := pb.DecodeVirtualServiceExport(before.Page.Chunk)
	require.NoError(t, err)
	require.NotEmpty(t, states)
	for _, state := range states {
		require.Equal(t, new(false), state.AdminEnabled)
	}
	next.Metadata = new("updated")
	update := &pb.UpdateVirtualServiceRequest{Vs: next, ExpectedToken: created.Accepted.Token}
	changed, err := client.UpdateVirtualService(ctx, update)
	require.NoError(t, err)
	require.NotEqual(t, created.Accepted.Token, changed.GetAccepted().GetToken())
	require.Equal(t, created.Accepted.Incarnation, changed.Accepted.Incarnation)
	_, err = client.UpdateVirtualService(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	update.ExpectedToken = changed.Accepted.Token
	next.Parent.Incarnation = []byte("other")
	_, err = client.UpdateVirtualService(ctx, update)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.True(t, proto.Equal(parent, read()))
	require.Len(t, list(), 1)
	retiredchanged, err := client.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequest{Name: vs.Name, ExpectedToken: changed.Accepted.Token})
	require.NoError(t, err)
	_, err = client.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{Name: vs.Name, ExpectedToken: retiredchanged.Accepted.Token})
	require.NoError(t, err)
	require.Empty(t, list())
	remove(parent.Token, codes.OK)
	remove(parent.Token, codes.NotFound)
	_, err = client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: name, Permit: unused})
	require.Equal(t, codes.Aborted, status.Code(err))
	child.Permit = prepare(pb.Kind_KIND_VIRTUAL_SERVICE, vs.Name)
	_, err = client.CreateVirtualService(ctx, child)
	require.Equal(t, codes.NotFound, status.Code(err))
	replacement := create()
	require.NotEqual(t, parent.Incarnation, replacement.Incarnation)
	remove(parent.Token, codes.Aborted)
	_, err = client.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: vs.Parent})
	require.Equal(t, codes.Aborted, status.Code(err))
	child.Permit = prepare(pb.Kind_KIND_VIRTUAL_SERVICE, vs.Name)
	_, err = client.CreateVirtualService(ctx, child)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.True(t, proto.Equal(replacement, read()))
}
