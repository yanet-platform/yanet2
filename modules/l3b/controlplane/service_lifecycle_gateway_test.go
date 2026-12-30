//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

func Test_L3BModule_ServiceLifecycleThroughGateway(t *testing.T) {
	_, client := sessionGateway(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		require.NotEmpty(t, grant.Permit)
		return grant.Permit
	}
	const name = "parent"
	create := func() *pb.AcceptedVersionT {
		t.Helper()
		result, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"},
			Name:   name,
			Permit: prepare(pb.KindService, name),
		})
		require.NoError(t, err)
		require.NoError(t, result.Accepted.Validate())
		return result.Accepted
	}
	read := func() *pb.AcceptedVersionT {
		t.Helper()
		result, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: name})
		require.NoError(t, err)
		p := result.Page
		require.True(t, p.Complete)
		require.Empty(t, p.NextCursor)
		require.Zero(t, p.Offset)
		require.EqualValues(t, len(p.Chunk), p.TotalBytes)
		require.EqualValues(t, 2, p.EncodingVersion)
		got, err := pb.DecodeServiceState(p.Chunk)
		require.NoError(t, err)
		require.Equal(t, name, got.Name)
		return p.Accepted
	}
	remove := func(token []byte, want codes.Code) {
		t.Helper()
		_, err := pb.Call(ctx, client.DeleteService, &pb.DeleteServiceRequestT{Name: name, ExpectedToken: token})
		require.Equal(t, want, status.Code(err), "%v", err)
	}
	unused := prepare(pb.KindService, name)
	parent := create()
	require.True(t, pb.Equal(parent, read()))
	_, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: name})
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	vs, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	vs.Parent = &pb.ObjectRefT{Name: name, Incarnation: parent.Incarnation}
	vs.MaxSessionSlots = new(uint32(1024))
	assignReals(vs)
	vs.Reals.Members[0].InitialWeight = new(uint32(250))
	list := func() []*pb.ObjectRefT {
		t.Helper()
		result, err := pb.Call(ctx, client.ListVirtualServices, &pb.ListVirtualServicesRequestT{Parent: vs.Parent, Limit: 1})
		require.NoError(t, err)
		require.True(t, result.Page.Complete)
		require.Empty(t, result.Page.NextCursor)
		return result.Page.References()
	}
	require.Empty(t, list())
	// An O02 enrollment can occur after an empty O05 without changing the Service token.
	child := &pb.CreateVirtualServiceRequestT{
		Vs:                  vs,
		Permit:              prepare(pb.KindVirtualService, vs.Name),
		InitialSessionSlots: new(uint32(64)),
	}
	created, err := pb.Call(ctx, client.CreateVirtualService, child)
	require.NoError(t, err)
	members := list()
	require.Len(t, members, 1)
	require.Equal(t, vs.Name, members[0].Name)
	require.Equal(t, created.Accepted.Incarnation, members[0].Incarnation)
	require.True(t, pb.Equal(parent, read()))
	remove([]byte("stale"), codes.Aborted)
	remove(parent.Token, codes.FailedPrecondition)
	before, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: vs.Name})
	require.NoError(t, err)
	require.True(t, before.Page.Complete)
	next, _, states, err := pb.DecodeVirtualState(before.Page.Chunk)
	require.NoError(t, err)
	require.NotEmpty(t, states)
	for _, state := range states {
		require.Equal(t, new(false), state.AdminEnabled)
	}
	next.Metadata = "updated"
	update := &pb.UpdateVirtualServiceRequestT{Vs: next, ExpectedToken: created.Accepted.Token}
	changed, err := pb.Call(ctx, client.UpdateVirtualService, update)
	require.NoError(t, err)
	require.NotEqual(t, created.Accepted.Token, changed.Accepted.Token)
	require.Equal(t, created.Accepted.Incarnation, changed.Accepted.Incarnation)
	_, err = pb.Call(ctx, client.UpdateVirtualService, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	update.ExpectedToken = changed.Accepted.Token
	next.Parent.Incarnation = []byte("other")
	_, err = pb.Call(ctx, client.UpdateVirtualService, update)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.True(t, pb.Equal(parent, read()))
	require.Len(t, list(), 1)
	ref := &pb.ObjectRefT{Name: vs.Name, Incarnation: changed.Accepted.Incarnation}
	admin := &pb.UpdateRealServerStateRequestT{
		Name: vs.Name, ExpectedToken: changed.Accepted.Token,
		Targets: []*pb.SetStateT{{Real: created.CreatedReals[0].Real, Enabled: new(false)}},
	}
	snapshot, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: vs.Name})
	require.NoError(t, err)
	publishReals(t, client, ref, 0, 200)
	unchanged, err := pb.Call(ctx, client.UpdateRealServerState, admin)
	require.NoError(t, err)
	require.True(t, pb.Equal(changed.Accepted, unchanged.Accepted))
	current, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: vs.Name})
	require.NoError(t, err)
	require.Equal(t, snapshot.Page.Chunk, current.Page.Chunk)
	admin.Targets[0].Enabled = new(true)
	enabled, err := pb.Call(ctx, client.UpdateRealServerState, admin)
	require.NoError(t, err)
	require.NotEqual(t, changed.Accepted.Token, enabled.Accepted.Token)
	published, err := pb.Call(ctx, client.ListRealServerStates, &pb.ListRealServerStatesRequestT{Vs: ref})
	require.NoError(t, err)
	require.Len(t, published.States, 2)
	require.True(t, published.States[1].AdminEnabled)
	require.EqualValues(t, 200, published.States[1].Weight)
	retiredchanged, err := pb.Call(ctx, client.RetireVirtualService, &pb.RetireVirtualServiceRequestT{Name: vs.Name, ExpectedToken: enabled.Accepted.Token})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.DeleteVirtualService, &pb.DeleteVirtualServiceRequestT{Name: vs.Name, ExpectedToken: retiredchanged.Accepted.Token})
	require.NoError(t, err)
	require.Empty(t, list())
	remove(parent.Token, codes.OK)
	remove(parent.Token, codes.NotFound)
	_, err = pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: unused})
	require.Equal(t, codes.Aborted, status.Code(err))
	child.Permit = prepare(pb.KindVirtualService, vs.Name)
	_, err = pb.Call(ctx, client.CreateVirtualService, child)
	require.Equal(t, codes.NotFound, status.Code(err))
	replacement := create()
	require.NotEqual(t, parent.Incarnation, replacement.Incarnation)
	remove(parent.Token, codes.Aborted)
	_, err = pb.Call(ctx, client.ListVirtualServices, &pb.ListVirtualServicesRequestT{Parent: vs.Parent})
	require.Equal(t, codes.Aborted, status.Code(err))
	child.Permit = prepare(pb.KindVirtualService, vs.Name)
	_, err = pb.Call(ctx, client.CreateVirtualService, child)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.True(t, pb.Equal(replacement, read()))
}
