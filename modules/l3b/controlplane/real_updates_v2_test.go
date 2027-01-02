package l3b_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
)

// applyState validates targets before checking the accepted token.
func applyState(m identity.RealUpdateBase, request *pb.UpdateRealServerStateRequestT) ([]byte, error) {
	if err := request.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return identity.ApplyRealUpdate(m, request.Name, request.ExpectedToken, request.Targets)
}

// realUpdateFixture fills the reservation with an absent and a zero port.
func realUpdateFixture(t *testing.T, scheduler pb.Scheduler) (identity.RealUpdateBase, *pb.RealRefT, *pb.RealRefT) {
	t.Helper()
	address := []byte{192, 0, 2, 1}
	first := &pb.RealRefT{Key: &pb.RealKeyT{DestinationAddress: address}, Incarnation: []byte{1}}
	second := &pb.RealRefT{Key: &pb.RealKeyT{DestinationAddress: address, Port: new(uint32(0))}, Incarnation: []byte{2}}
	service := &pb.VirtualServiceT{
		Name:           "vs",
		Parent:         &pb.ObjectRefT{Name: "parent", Incarnation: []byte{3}},
		Key:            &pb.VsKeyT{Vip: []byte{192, 0, 2, 20}},
		Scheduler:      new(scheduler),
		SourceBaseIpv4: []byte{192, 0, 2, 30},
		Reals:          &pb.RealListT{Members: []*pb.RealT{{Key: second.Key}, {Key: first.Key}}},
	}
	body, err := pb.EncodeVirtualState(service, 64, []pb.AcceptedRealT{
		{Real: first, ConfiguredWeight: 50, AdminEnabled: new(true)},
		{Real: second, ConfiguredWeight: 150, AdminEnabled: new(true)},
	})
	require.NoError(t, err)
	return identity.RealUpdateBase{Token: []byte("current"), Export: body}, first, second
}

// Test_ReconcileRealStates_Continuity verifies that changing order and initial
// weights preserves manual settings, while readdition starts a new lifetime.
func Test_ReconcileRealStates_Continuity(t *testing.T) {
	base, first, second := realUpdateFixture(t, pb.SchedulerWrr)
	service, _, current, err := pb.DecodeVirtualState(base.Export)
	require.NoError(t, err)
	service.Reals.Members[0].InitialWeight = new(uint32(0))
	ordered, err := identity.ReconcileRealStates(service, current)
	require.NoError(t, err)
	require.Len(t, ordered, 2)
	require.True(t, pb.Equal(second, ordered[0].Real))
	require.Equal(t, uint32(150), ordered[0].ConfiguredWeight)
	require.True(t, *ordered[0].AdminEnabled)
	require.True(t, pb.Equal(first, ordered[1].Real))
	require.Equal(t, uint32(50), ordered[1].ConfiguredWeight)

	members := service.Reals.Members
	service.Reals = &pb.RealListT{Members: members[1:]}
	remaining, err := identity.ReconcileRealStates(service, ordered)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	service.Reals = &pb.RealListT{Members: members}
	readded, err := identity.ReconcileRealStates(service, remaining)
	require.NoError(t, err)
	require.Len(t, readded[0].Real.Incarnation, 32)
	require.NotEqual(t, second.Incarnation, readded[0].Real.Incarnation)
	require.False(t, *readded[0].AdminEnabled)
	require.Zero(t, readded[0].ConfiguredWeight)
	require.True(t, pb.Equal(first, readded[1].Real))
	*readded[1].AdminEnabled = false
	readded[1].Real.Incarnation[0]++
	require.True(t, *remaining[0].AdminEnabled)
	require.True(t, pb.Equal(first, remaining[0].Real))
}

// Test_ReconcileRealStates_ExportReplay verifies that reordering preserves a
// disabled real and that only a current token permits an equal replay.
func Test_ReconcileRealStates_ExportReplay(t *testing.T) {
	base, first, second := realUpdateFixture(t, pb.SchedulerHash)
	request := &pb.UpdateRealServerStateRequestT{
		Name:          "vs",
		ExpectedToken: base.Token,
		Targets:       []*pb.SetStateT{{Real: second, Enabled: new(false)}},
	}
	weighted, err := applyState(base, request)
	require.NoError(t, err)
	service, slots, current, err := pb.DecodeVirtualState(weighted)
	require.NoError(t, err)
	members := service.Reals.Members
	members[0], members[1] = members[1], members[0]
	ordered, err := identity.ReconcileRealStates(service, current)
	require.NoError(t, err)
	reordered, err := pb.EncodeVirtualState(service, slots, ordered)
	require.NoError(t, err)
	require.NotEqual(t, weighted, reordered)
	accepted, _, states, err := pb.DecodeVirtualState(reordered)
	require.NoError(t, err)
	require.True(t, pb.Equal(first.Key, accepted.Reals.Members[0].Key))
	require.True(t, pb.Equal(second.Key, accepted.Reals.Members[1].Key))
	require.Equal(t, uint32(50), states[0].ConfiguredWeight)
	require.False(t, *states[1].AdminEnabled)

	next := identity.RealUpdateBase{Token: []byte("reordered"), Export: reordered}
	replay, err := applyState(next, request)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Nil(t, replay)
	request.ExpectedToken = next.Token
	replay, err = applyState(next, request)
	require.NoError(t, err)
	require.Nil(t, replay)
}

// Test_ReconcileRealStates_Admission verifies that removal cannot shrink the
// reservation below the retained weights and new members receive an incarnation.
func Test_ReconcileRealStates_Admission(t *testing.T) {
	base, _, _ := realUpdateFixture(t, pb.SchedulerWlc)
	service, _, current, err := pb.DecodeVirtualState(base.Export)
	require.NoError(t, err)
	service.Reals = &pb.RealListT{Members: service.Reals.Members[:1]}
	retained, err := identity.ReconcileRealStates(service, current)
	require.NoError(t, err)
	service.Scheduler = new(pb.SchedulerHash)
	result, err := identity.ReconcileRealStates(service, retained)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, result)
	result, err = identity.ReconcileRealStates(service, nil)
	require.NoError(t, err)
	require.Equal(t, uint32(1), result[0].ConfiguredWeight)
	require.False(t, *result[0].AdminEnabled)
	require.Len(t, result[0].Real.Incarnation, 32)
}

// Test_RealUpdateBase_StateErrorOrder verifies that duplicates precede token
// checks and a failed target leaves the original export intact.
func Test_RealUpdateBase_StateErrorOrder(t *testing.T) {
	base, first, second := realUpdateFixture(t, pb.SchedulerHash)
	original := bytes.Clone(base.Export)
	stale := pb.Clone(second, pb.GetRootAsRealRef)
	stale.Incarnation = []byte("old")
	missing := pb.Clone(first, pb.GetRootAsRealRef)
	missing.Key.DestinationAddress[3]++
	for _, tc := range []struct {
		name  string
		token string
		refs  []*pb.RealRefT
		want  codes.Code
	}{
		{"duplicate before token", "stale", []*pb.RealRefT{second, stale}, codes.InvalidArgument},
		{"token before lookup", "stale", []*pb.RealRefT{missing}, codes.Aborted},
		{"missing before stale", "current", []*pb.RealRefT{first, missing, stale}, codes.NotFound},
		{"stale before missing", "current", []*pb.RealRefT{first, stale, missing}, codes.Aborted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &pb.UpdateRealServerStateRequestT{Name: "vs", ExpectedToken: []byte(tc.token)}
			for _, ref := range tc.refs {
				request.Targets = append(request.Targets, &pb.SetStateT{Real: ref, Enabled: new(false)})
			}
			candidate, err := applyState(base, request)
			require.Equal(t, tc.want, status.Code(err))
			require.Nil(t, candidate)
			require.Equal(t, original, base.Export)
		})
	}
	request := &pb.UpdateRealServerStateRequestT{
		Name:          "vs",
		ExpectedToken: base.Token,
		Targets:       []*pb.SetStateT{{Real: first, Enabled: new(false)}},
	}
	candidate, err := applyState(base, request)
	require.NoError(t, err)
	require.NotEmpty(t, candidate)
	base.Export = candidate
	replay, err := applyState(base, request)
	require.NoError(t, err)
	require.Nil(t, replay)
	request.ExpectedToken = []byte("previous")
	replay, err = applyState(base, request)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Nil(t, replay)
}

// Test_RealUpdateBase_EnableChecksDisabledWeight verifies that a stored
// weight can prevent re-enabling a real when the reservation is full.
func Test_RealUpdateBase_EnableChecksDisabledWeight(t *testing.T) {
	base, first, _ := realUpdateFixture(t, pb.SchedulerWrr)
	state := &pb.UpdateRealServerStateRequestT{
		Name:          "vs",
		ExpectedToken: base.Token,
		Targets:       []*pb.SetStateT{{Real: first, Enabled: new(false)}},
	}
	disabled, err := applyState(base, state)
	require.NoError(t, err)
	base = identity.RealUpdateBase{Token: []byte("disabled"), Export: disabled}
	vs, slots, rows, err := pb.DecodeVirtualState(disabled)
	require.NoError(t, err)
	rows[0].ConfiguredWeight = 51
	weighted, err := pb.EncodeVirtualState(vs, slots, rows)
	require.NoError(t, err)
	base = identity.RealUpdateBase{Token: []byte("weighted"), Export: weighted}
	state.ExpectedToken = base.Token
	state.Targets[0].Enabled = new(true)
	candidate, err := applyState(base, state)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, candidate)
}
