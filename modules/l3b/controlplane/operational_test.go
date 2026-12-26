//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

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
