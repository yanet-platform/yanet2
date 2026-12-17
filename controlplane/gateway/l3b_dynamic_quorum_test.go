//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"context"
	"encoding/hex"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// The bound real has HTTP and TCP checks; only HTTP supplies quorum weight.
func checkDynamicQuorum(t *testing.T, ctx context.Context, client pb.L3BServiceClient, permissions string,
	open func() *pb.HealthContext, probe func(string) *pb.CheckerEvidence, state func(bool) *pb.RealRuntime,
) {
	t.Helper()
	clock := func() uint64 {
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		return now
	}
	waitFor := func(deadline uint64) {
		t.Helper()
		for clock() < deadline {
			require.NoError(t, ctx.Err())
			time.Sleep(2 * time.Millisecond)
		}
	}
	first := open()
	initial := probe("initial")
	initial.QuorumWeight = new(uint32(12))
	view := func(header *pb.HealthContext, observation *pb.CheckerEvidence) {
		t.Helper()
		other := probe("other")
		other.CheckerId = []byte("tcp")
		other.QuorumWeight = new(uint32(99))
		reply, err := client.SubmitHealthView(ctx, &pb.SubmitHealthViewRequest{
			Context: header,
			Checks:  []*pb.CheckerEvidence{observation, other},
		})
		require.NoError(t, err)
		require.EqualValues(t, 1, reply.GetOutcome().GetAcceptedSequence())
	}
	view(first, initial)
	vsID := hex.EncodeToString(initial.Vs.Incarnation)
	realID := hex.EncodeToString(initial.Real.Incarnation)
	source := op.QuorumSource{Assignment: "edge-checks", Revision: "r1", Checker: "http"}
	policy := op.QuorumPolicy{
		Threshold:  10,
		Hysteresis: 2,
		Dynamic:    map[string]map[string]op.QuorumSource{vsID: {realID: source}},
	}
	row := op.VIPService{
		VIP:             netip.MustParseAddr("192.0.2.20"),
		Module:          "test",
		VirtualServices: []string{initial.Vs.Name},
	}
	var q op.Quorum
	check := func(weight *uint32, deadline *uint64, ready bool) {
		t.Helper()
		observed := state(true)
		want := &pb.QuorumObservation{
			AssignmentId:   first.AssignmentId,
			ConfigRevision: first.ConfigRevision,
			CheckerId:      initial.CheckerId,
			Weight:         weight,
			DeadlineMs:     deadline,
		}
		require.True(t, proto.Equal(want, observed.Quorum), "got %v, want %v", observed.Quorum, want)
		target, err := op.ReadServingTarget(ctx, client, row)
		require.NoError(t, err)
		// A failed quorum must not be explained by failed worker adoption or health.
		local, err := op.CheckServing(ctx, client, target, clock)
		require.NoError(t, err)
		require.Equal(t, observed.GetDeadlineMs(), local)
		until, err := q.Check(ctx, client, target, policy, clock)
		if ready {
			require.NoError(t, err)
			require.Equal(t, min(*deadline, local), until)
		} else {
			require.Error(t, err)
			require.Zero(t, until)
		}
	}
	cutoff := initial.ProbeStartedMs + 1800
	check(initial.QuorumWeight, &cutoff, true)
	delta := func(header *pb.HealthContext, seq uint64, evidence *pb.CheckerEvidence, code codes.Code) {
		t.Helper()
		next := proto.CloneOf(header)
		next.Seq = seq
		result, err := client.SubmitHealthDelta(ctx, &pb.SubmitHealthDeltaRequest{
			Context: next,
			Checks:  []*pb.CheckerEvidence{evidence},
		})
		require.Equal(t, code, status.Code(err), "%v", err)
		if code == codes.OK {
			require.Equal(t, seq, result.GetOutcome().GetAcceptedSequence())
		}
	}
	for _, revision := range []string{"r0", "r2"} {
		wrong := proto.CloneOf(first)
		wrong.ConfigRevision = []byte(revision)
		change := probe(revision)
		change.QuorumWeight = new(uint32(0))
		delta(wrong, 2, change, codes.Aborted)
		_, err := client.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: wrong})
		require.Equal(t, codes.Aborted, status.Code(err))
	}
	waitFor(initial.ProbeStartedMs + 900)
	missing := probe("fresh-health")
	delta(first, 2, missing, codes.OK)
	require.Greater(t, state(true).GetDeadlineMs(), cutoff)
	check(initial.QuorumWeight, &cutoff, true)
	beat := proto.CloneOf(first)
	beat.Seq = 3
	_, err := client.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: beat})
	require.NoError(t, err)
	check(initial.QuorumWeight, &cutoff, true)
	waitFor(cutoff)
	check(nil, nil, false)
	zero := probe("explicit-zero")
	zero.QuorumWeight = new(uint32(0))
	delta(first, 4, zero, codes.OK)
	check(zero.QuorumWeight, new(zero.ProbeStartedMs+1800), false)
	waitFor(zero.ProbeCompletedMs + 1)
	fresh := probe("fresh-weight")
	fresh.QuorumWeight = new(uint32(12))
	delta(first, 5, fresh, codes.OK)
	check(fresh.QuorumWeight, new(fresh.ProbeStartedMs+1800), true)
	// D9: a new sequence and later timestamps cannot refresh the same probe.
	waitFor(fresh.ProbeCompletedMs + 1)
	band := probe("band")
	band.QuorumWeight = new(uint32(11))
	delta(first, 6, band, codes.OK)
	bandUntil := band.ProbeStartedMs + 1800
	check(band.QuorumWeight, &bandUntil, true)
	waitFor(band.ProbeCompletedMs + 1)
	repeated := probe("band")
	repeated.QuorumWeight = new(uint32(11))
	delta(first, 7, repeated, codes.Aborted)
	check(band.QuorumWeight, &bandUntil, true)
	delta(first, 8, probe("gap"), codes.FailedPrecondition)
	check(nil, nil, false)

	second := open()
	require.Equal(t, first.ActivationId, second.ActivationId)
	require.NotEqual(t, first.StreamId, second.StreamId)
	delta(first, 6, fresh, codes.Aborted)
	view(second, probe("new-view"))
	check(nil, nil, false)
	waitFor(clock() + 1)
	fresh = probe("second-weight")
	fresh.QuorumWeight = new(uint32(12))
	delta(second, 2, fresh, codes.OK)
	check(fresh.QuorumWeight, new(fresh.ProbeStartedMs+1800), true)
	// Repeat without a gap so that reopen itself has to clear the live weight.
	third := open()
	view(third, probe("third-view"))
	check(nil, nil, false)

	grants, err := os.ReadFile(permissions)
	require.NoError(t, err)
	setPermissions := func(data []byte, code codes.Code) {
		t.Helper()
		require.NoError(t, os.WriteFile(permissions+".next", data, 0600))
		require.NoError(t, os.Rename(permissions+".next", permissions))
		require.Eventually(t, func() bool {
			_, err := client.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: third})
			return status.Code(err) == code
		}, time.Second, 5*time.Millisecond)
	}
	previous, err := op.ReadServingTarget(ctx, client, row)
	require.NoError(t, err)
	setPermissions([]byte("permissions: {}\n"), codes.PermissionDenied)
	until, err := q.Check(ctx, client, previous, policy, clock)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Zero(t, until)
	denied := probe("denied")
	denied.QuorumWeight = new(uint32(12))
	delta(third, 2, denied, codes.PermissionDenied)
	deniedBeat := proto.CloneOf(third)
	deniedBeat.Seq = 2
	_, err = client.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: deniedBeat})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: third.AssignmentId, ActivationId: third.ActivationId})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	setPermissions(grants, codes.OK)
	check(nil, nil, false)
	waitFor(clock() + 1)
	allowed := probe("after-grant")
	allowed.QuorumWeight = new(uint32(12))
	delta(third, 2, allowed, codes.OK)
	check(allowed.QuorumWeight, new(allowed.ProbeStartedMs+1800), true)
}
