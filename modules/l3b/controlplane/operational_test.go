//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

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
