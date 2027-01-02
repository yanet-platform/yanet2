//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"bytes"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_OperationalInputs checks assignment fencing and independent topology tokens over gRPC.
func Test_OperationalInputs(t *testing.T) {
	dataplane, client := sessionGateway(t)
	ctx := t.Context()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{Name: "parent", PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Permit: prepare(pb.KindService, "parent")})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	vs, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	vs.Parent.Incarnation = parent.Accepted.Incarnation
	vs.MaxSessionSlots = new(uint32(1024))
	for idx, r := range vs.Reals.Members {
		r.InitialAdminEnabled = new(true)
		r.AssignmentId = bytes.Repeat([]byte{byte(idx + 1)}, 32)
	}
	vs.Reals.Members[0].InitialWeight = new(uint32(150))
	vs.Reals.Members[1].InitialWeight = new(uint32(0))
	created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{Vs: vs, InitialSessionSlots: new(uint32(64)), Permit: prepare(pb.KindVirtualService, vs.Name)})
	require.NoError(t, err)
	require.Len(t, created.CreatedReals, 2)
	ref := &pb.ObjectRefT{Name: vs.Name, Incarnation: created.Accepted.Incarnation}
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	row := created.CreatedReals[0]
	target := &pb.SetOperationalStateT{Real: row.Real, AssignmentId: row.AssignmentId, Sequence: 1, ExpectedToken: row.Token, Enabled: new(true), Weight: new(uint32(12)), ValidUntilMs: new(now + 60000)}
	apply := func() *pb.RealServerUpdateTargetT {
		t.Helper()
		response, err := pb.Call(ctx, client.BatchUpdateRealServerState, &pb.BatchUpdateRealServerStateRequestT{Groups: []*pb.BatchUpdateRealServerStateGroupT{
			{Vs: &pb.ObjectRefT{Name: "missing", Incarnation: ref.Incarnation}, Targets: []*pb.SetOperationalStateT{target}},
			{Vs: ref, Targets: []*pb.SetOperationalStateT{target}},
		}})
		require.NoError(t, err)
		require.Len(t, response.Results, 2)
		require.EqualValues(t, codes.NotFound, response.Results[0].Error.Code)
		require.Nil(t, response.Results[1].Error)
		require.Len(t, response.Results[1].Targets, 1)
		return response.Results[1].Targets[0]
	}
	// Refused conversions leave the old generation and input token available for retry.
	original := dataplane.Instance().Cp.CpConfigGen.Load()
	for _, tc := range []struct {
		worker, until uint64
		weights       [2]uint32
		code          codes.Code
	}{
		{0, now + 60000, [2]uint32{12, 1}, codes.Unavailable},
		{4_000_000_000_000, math.MaxUint64, [2]uint32{12, 1}, codes.Unavailable},
		{4_000_000_000_000, now + 15_000_000_000_000, [2]uint32{12, 1}, codes.Unavailable},
		{4_000_000_000_000, 1, [2]uint32{101, 100}, codes.InvalidArgument},
	} {
		setWorkerMillis(t, dataplane, tc.worker)
		request := operationalBatch(ref, created.CreatedReals, now+60000, tc.weights[:]...)
		targets := request.Groups[0].Targets
		targets[0].ValidUntilMs = &tc.until
		if tc.worker == 0 {
			targets[1].Enabled = new(false)
			targets[1].ValidUntilMs = new(uint64(0))
		}
		resp, err := pb.Call(ctx, client.BatchUpdateRealServerState, request)
		require.NoError(t, err)
		require.NotNil(t, resp.Results[0].Error, "worker=%d until=%d", tc.worker, tc.until)
		require.EqualValues(t, tc.code, resp.Results[0].Error.Code)
		require.Len(t, resp.Results[0].Targets, 2)
		for _, result := range resp.Results[0].Targets {
			require.True(t, result.NotApplied)
			require.Empty(t, result.Token)
		}
		require.Same(t, original, dataplane.Instance().Cp.CpConfigGen.Load())
		current, err := pb.Call(ctx, client.ListRealServerStates, &pb.ListRealServerStatesRequestT{Vs: ref})
		require.NoError(t, err)
		require.ElementsMatch(t, created.CreatedReals, current.States)
	}
	token := apply().Token
	require.Len(t, token, 32)
	replay := apply().Conflict
	require.Equal(t, token, replay.Token)
	require.Equal(t, pb.Value(target.ValidUntilMs), replay.ValidUntilMs)
	target.ExpectedToken = token
	require.EqualValues(t, codes.Aborted, apply().Error.Code)
	read := func() *pb.RealServerStateT {
		t.Helper()
		req := &pb.ListRealServerStatesRequestT{Vs: ref, Limit: 1}
		for range 2 {
			resp, err := pb.Call(ctx, client.ListRealServerStates, req)
			require.NoError(t, err)
			require.Len(t, resp.States, 1)
			if pb.Equal(row.Real, resp.States[0].Real) {
				return resp.States[0]
			}
			require.NotEmpty(t, resp.End.NextCursor)
			req.Cursor = resp.End.NextCursor
		}
		t.Fatal("missing real")
		return nil
	}
	vs.Metadata = "changed"
	changed, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: vs, ExpectedToken: created.Accepted.Token})
	require.NoError(t, err)
	require.True(t, pb.Equal(replay, read()))
	checkEffective := func(enabled bool) {
		t.Helper()
		reply, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: vs.Name})
		require.NoError(t, err)
		for _, real := range reply.Page.Reals {
			if pb.Equal(real.Real, row.Real) {
				require.True(t, pb.Value(real.HealthEligible))
				require.Equal(t, enabled, pb.Value(real.EffectiveEnabled))
				require.Equal(t, pb.Value(target.ValidUntilMs), pb.Value(real.DeadlineMs))
				require.EqualValues(t, 12, real.ConfiguredWeight)
				return
			}
		}
		t.Fatal("missing real status")
	}
	checkEffective(true)
	for _, enabled := range []bool{false, true} {
		admin, err := pb.Call(ctx, client.UpdateRealServerState, &pb.UpdateRealServerStateRequestT{
			Name: vs.Name, ExpectedToken: changed.Accepted.Token,
			Targets: []*pb.SetStateT{{Real: row.Real, Enabled: &enabled}},
		})
		require.NoError(t, err)
		changed.Accepted = admin.Accepted
		checkEffective(enabled)
		replay.AdminEnabled = enabled
		require.True(t, pb.Equal(replay, read()))
	}
	target.Sequence++
	target.ValidUntilMs = new(uint64(1))
	require.NotEmpty(t, apply().Token)
	status, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: vs.Name})
	require.NoError(t, err)
	require.Len(t, status.Page.Reals, 2)
	for _, real := range status.Page.Reals {
		require.False(t, pb.Value(real.EffectiveEnabled))
	}
	page, err := pb.Call(ctx, client.ListRealServerStates, &pb.ListRealServerStatesRequestT{Vs: ref, Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, page.End.NextCursor)
	other := created.CreatedReals[1]
	second := pb.Clone(target, pb.GetRootAsSetOperationalState)
	second.Real, second.AssignmentId, second.ExpectedToken = other.Real, other.AssignmentId, other.Token
	batch, err := pb.Call(ctx, client.BatchUpdateRealServerState, &pb.BatchUpdateRealServerStateRequestT{Groups: []*pb.BatchUpdateRealServerStateGroupT{
		{}, {}, {Vs: ref, Targets: []*pb.SetOperationalStateT{target, second}},
	}})
	require.NoError(t, err)
	require.Len(t, batch.Results, 3)
	for _, bad := range batch.Results[:2] {
		require.EqualValues(t, codes.InvalidArgument, bad.Error.Code)
	}
	group := batch.Results[2]
	require.Nil(t, group.Error)
	require.Len(t, group.Targets, 2)
	require.NotNil(t, group.Targets[0].Conflict)
	require.NotEmpty(t, group.Targets[1].Token)
	last, err := pb.Call(ctx, client.ListRealServerStates, &pb.ListRealServerStatesRequestT{Vs: ref, Limit: 1, Cursor: page.End.NextCursor})
	require.NoError(t, err)
	require.True(t, last.End.Complete)
	require.Len(t, last.States, 1)
	require.False(t, pb.Equal(page.States[0].Real, last.States[0].Real))
	all, err := pb.Call(ctx, client.ListRealServerStates, &pb.ListRealServerStatesRequestT{Vs: ref})
	require.NoError(t, err)
	require.Len(t, all.States, 2)
	for _, current := range all.States {
		if pb.Equal(current.Real, other.Real) {
			require.Equal(t, group.Targets[1].Token, current.Token)
		} else {
			require.True(t, pb.Equal(group.Targets[0].Conflict, current))
		}
	}
	// The zero-port real comes last in the snapshot but first in the descriptor.
	publishReals(t, client, ref, 50, 150)
	publishReals(t, client, ref, 150, 50)
	prior := read()
	require.EqualValues(t, 50, prior.Weight)
	shrunk := pb.Clone(vs, pb.GetRootAsVirtualService)
	shrunk.Reals.Members = shrunk.Reals.Members[1:]
	shrunk.Reals.Members[0].AssignmentId = bytes.Repeat([]byte{4}, 32)
	_, err = pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: shrunk, ExpectedToken: changed.Accepted.Token})
	require.Equal(t, codes.InvalidArgument, grpcstatus.Code(err))
	vs.Reals.Members[0].AssignmentId = bytes.Repeat([]byte{3}, 32)
	reassigned, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: vs, ExpectedToken: changed.Accepted.Token})
	require.NoError(t, err)
	reset := read()
	require.False(t, reset.Enabled)
	require.Zero(t, reset.ValidUntilMs)
	require.Zero(t, reset.Sequence)
	require.NotEqual(t, prior.Token, reset.Token)
	require.Equal(t, prior.Weight, reset.Weight)
	require.EqualValues(t, codes.FailedPrecondition, apply().Error.Code)
	vs.Reals.Members[0].AssignmentId = row.AssignmentId
	_, err = pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: vs, ExpectedToken: reassigned.Accepted.Token})
	require.NoError(t, err)
	target.ExpectedToken = row.Token
	require.NotNil(t, apply().Conflict)
}

func assignReals(vs *pb.VirtualServiceT) {
	for idx, member := range vs.Reals.Members {
		member.AssignmentId = bytes.Repeat([]byte{byte(idx + 1)}, 32)
	}
}
func operationalBatch(ref *pb.ObjectRefT, rows []*pb.RealServerStateT, until uint64, weights ...uint32) *pb.BatchUpdateRealServerStateRequestT {
	group := &pb.BatchUpdateRealServerStateGroupT{Vs: ref}
	for idx, row := range rows {
		group.Targets = append(group.Targets, &pb.SetOperationalStateT{Real: row.Real, AssignmentId: row.AssignmentId, ExpectedToken: row.Token, Sequence: row.Sequence + 1, Enabled: new(true), ValidUntilMs: &until, Weight: &weights[idx]})
	}
	return &pb.BatchUpdateRealServerStateRequestT{Groups: []*pb.BatchUpdateRealServerStateGroupT{group}}
}
func publishReals(t *testing.T, client *pb.L3bServiceClient, ref *pb.ObjectRefT, weights ...uint32) {
	t.Helper()
	states, err := pb.Call(t.Context(), client.ListRealServerStates, &pb.ListRealServerStatesRequestT{Vs: ref})
	require.NoError(t, err)
	require.Len(t, states.States, len(weights))
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	res, err := pb.Call(t.Context(), client.BatchUpdateRealServerState, operationalBatch(ref, states.States, now+60000, weights...))
	require.NoError(t, err)
	require.Nil(t, res.Results[0].Error)
	require.Len(t, res.Results[0].Targets, len(weights))
	for _, r := range res.Results[0].Targets {
		require.NotEmpty(t, r.Token)
	}
}
