//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_OperationalInputs checks assignment fencing and independent topology tokens over gRPC.
func Test_OperationalInputs(t *testing.T) {
	_, client := sessionGateway(t)
	ctx := t.Context()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Permit: prepare(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	vs, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	vs.Parent.Incarnation = parent.Accepted.Incarnation
	vs.MaxSessionSlots = new(uint32(1024))
	for i, r := range vs.Reals.Members {
		r.InitialAdminEnabled = new(true)
		r.AssignmentId = bytes.Repeat([]byte{byte(i + 1)}, 32)
	}
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: vs, InitialSessionSlots: new(uint32(64)), Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE, vs.Name)})
	require.NoError(t, err)
	require.Len(t, created.CreatedReals, 2)
	ref := &pb.ObjectRef{Name: vs.Name, Incarnation: created.Accepted.Incarnation}
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	row := created.CreatedReals[0]
	target := &pb.SetOperationalState{Real: row.Real, AssignmentId: row.AssignmentId, Sequence: 1, ExpectedToken: row.Token, Enabled: new(true), Weight: new(uint32(12)), ValidUntilMs: new(now + 60000)}
	apply := func() *pb.RealServerUpdateTarget {
		t.Helper()
		response, err := client.BatchUpdateRealServerState(ctx, &pb.BatchUpdateRealServerStateRequest{Groups: []*pb.BatchUpdateRealServerStateGroup{
			{Vs: &pb.ObjectRef{Name: "missing", Incarnation: ref.Incarnation}, Targets: []*pb.SetOperationalState{target}},
			{Vs: ref, Targets: []*pb.SetOperationalState{target}},
		}})
		require.NoError(t, err)
		require.Len(t, response.Results, 2)
		require.EqualValues(t, codes.NotFound, response.Results[0].GetError().GetCode())
		require.Nil(t, response.Results[1].Error)
		require.Len(t, response.Results[1].Targets, 1)
		return response.Results[1].Targets[0]
	}
	token := apply().GetToken()
	require.Len(t, token, 32)
	replay := apply().GetConflict()
	require.Equal(t, token, replay.GetToken())
	require.Equal(t, target.GetValidUntilMs(), replay.GetValidUntilMs())
	target.ExpectedToken = token
	require.EqualValues(t, codes.Aborted, apply().GetError().GetCode())
	read := func() *pb.RealServerState {
		t.Helper()
		req := &pb.ListRealServerStatesRequest{Vs: ref, Limit: 1}
		for range 2 {
			resp, err := client.ListRealServerStates(ctx, req)
			require.NoError(t, err)
			require.Len(t, resp.States, 1)
			if proto.Equal(row.Real, resp.States[0].Real) {
				return resp.States[0]
			}
			require.NotEmpty(t, resp.End.NextCursor)
			req.Cursor = resp.End.NextCursor
		}
		t.Fatal("missing real")
		return nil
	}
	vs.Metadata = new("changed")
	changed, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: vs, ExpectedToken: created.Accepted.Token})
	require.NoError(t, err)
	require.True(t, proto.Equal(replay, read()))
	checkEffective := func(enabled bool) {
		t.Helper()
		reply, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: vs.Name})
		require.NoError(t, err)
		for _, real := range reply.Page.Reals {
			if proto.Equal(real.Real, row.Real) {
				require.True(t, real.GetHealthEligible())
				require.Equal(t, enabled, real.GetEffectiveEnabled())
				require.Equal(t, target.GetValidUntilMs(), real.GetDeadlineMs())
				require.EqualValues(t, 12, real.GetConfiguredWeight())
				return
			}
		}
		t.Fatal("missing real status")
	}
	checkEffective(true)
	for _, enabled := range []bool{false, true} {
		admin, err := client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: vs.Name, ExpectedToken: changed.Accepted.Token,
			Targets: []*pb.SetState{{Real: row.Real, Enabled: &enabled}},
		})
		require.NoError(t, err)
		changed.Accepted = admin.Accepted
		checkEffective(enabled)
		replay.AdminEnabled = enabled
		require.True(t, proto.Equal(replay, read()))
	}
	target.Sequence++
	target.ValidUntilMs = new(uint64(1))
	require.NotEmpty(t, apply().GetToken())
	status, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: vs.Name})
	require.NoError(t, err)
	require.Len(t, status.Page.Reals, 2)
	for _, real := range status.Page.Reals {
		require.False(t, real.GetEffectiveEnabled())
	}
	page, err := client.ListRealServerStates(ctx, &pb.ListRealServerStatesRequest{Vs: ref, Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, page.End.NextCursor)
	other := created.CreatedReals[1]
	second := proto.CloneOf(target)
	second.Real, second.AssignmentId, second.ExpectedToken = other.Real, other.AssignmentId, other.Token
	batch, err := client.BatchUpdateRealServerState(ctx, &pb.BatchUpdateRealServerStateRequest{Groups: []*pb.BatchUpdateRealServerStateGroup{
		{}, {}, {Vs: ref, Targets: []*pb.SetOperationalState{target, second}},
	}})
	require.NoError(t, err)
	require.Len(t, batch.Results, 3)
	for _, bad := range batch.Results[:2] {
		require.EqualValues(t, codes.InvalidArgument, bad.GetError().GetCode())
	}
	group := batch.Results[2]
	require.Nil(t, group.Error)
	require.Len(t, group.Targets, 2)
	require.NotNil(t, group.Targets[0].GetConflict())
	require.NotEmpty(t, group.Targets[1].GetToken())
	last, err := client.ListRealServerStates(ctx, &pb.ListRealServerStatesRequest{Vs: ref, Limit: 1, Cursor: page.End.NextCursor})
	require.NoError(t, err)
	require.True(t, last.End.Complete)
	require.Len(t, last.States, 1)
	require.False(t, proto.Equal(page.States[0].Real, last.States[0].Real))
	all, err := client.ListRealServerStates(ctx, &pb.ListRealServerStatesRequest{Vs: ref})
	require.NoError(t, err)
	require.Len(t, all.States, 2)
	for _, current := range all.States {
		if proto.Equal(current.Real, other.Real) {
			require.Equal(t, group.Targets[1].GetToken(), current.Token)
		} else {
			require.True(t, proto.Equal(group.Targets[0].GetConflict(), current))
		}
	}
	vs.Reals.Members[0].AssignmentId = bytes.Repeat([]byte{3}, 32)
	reassigned, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: vs, ExpectedToken: changed.Accepted.Token})
	require.NoError(t, err)
	require.False(t, read().Enabled)
	require.EqualValues(t, codes.FailedPrecondition, apply().GetError().GetCode())
	vs.Reals.Members[0].AssignmentId = row.AssignmentId
	_, err = client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: vs, ExpectedToken: reassigned.Accepted.Token})
	require.NoError(t, err)
	target.ExpectedToken = row.Token
	require.NotNil(t, apply().GetConflict())
}

func assignReals(vs *pb.VirtualService) {
	for i, member := range vs.Reals.Members {
		member.AssignmentId = bytes.Repeat([]byte{byte(i + 1)}, 32)
	}
}
func operationalBatch(ref *pb.ObjectRef, rows []*pb.RealServerState, until uint64, weights ...uint32) *pb.BatchUpdateRealServerStateRequest {
	group := &pb.BatchUpdateRealServerStateGroup{Vs: ref}
	for i, row := range rows {
		group.Targets = append(group.Targets, &pb.SetOperationalState{Real: row.Real, AssignmentId: row.AssignmentId, ExpectedToken: row.Token, Sequence: row.Sequence + 1, Enabled: new(true), ValidUntilMs: &until, Weight: &weights[i]})
	}
	return &pb.BatchUpdateRealServerStateRequest{Groups: []*pb.BatchUpdateRealServerStateGroup{group}}
}
func publishReals(t *testing.T, client pb.L3BServiceClient, ref *pb.ObjectRef, weights ...uint32) {
	t.Helper()
	states, err := client.ListRealServerStates(t.Context(), &pb.ListRealServerStatesRequest{Vs: ref})
	require.NoError(t, err)
	require.Len(t, states.States, len(weights))
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	res, err := client.BatchUpdateRealServerState(t.Context(), operationalBatch(ref, states.States, now+60000, weights...))
	require.NoError(t, err)
	require.Nil(t, res.Results[0].Error)
	require.Len(t, res.Results[0].Targets, len(weights))
	for _, r := range res.Results[0].Targets {
		require.NotEmpty(t, r.GetToken())
	}
}
