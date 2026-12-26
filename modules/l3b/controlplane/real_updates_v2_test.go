package l3b_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
)

// applyState validates targets before checking the accepted token.
func applyState(m identity.RealUpdateBase, request *l3bpb.UpdateRealServerStateRequest) ([]byte, error) {
	if err := request.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return identity.ApplyRealUpdate(m, request.GetName(), request.GetExpectedToken(), request.GetTargets())
}

// realUpdateFixture fills the reservation with an absent and a zero port.
func realUpdateFixture(t *testing.T, scheduler l3bpb.Scheduler) (identity.RealUpdateBase, *l3bpb.RealRef, *l3bpb.RealRef) {
	t.Helper()
	address := []byte{192, 0, 2, 1}
	first := &l3bpb.RealRef{Key: &l3bpb.RealKey{DestinationAddress: address}, Incarnation: []byte{1}}
	second := &l3bpb.RealRef{Key: &l3bpb.RealKey{DestinationAddress: address, Port: proto.Uint32(0)}, Incarnation: []byte{2}}
	service := &l3bpb.VirtualService{
		Name:           "vs",
		Parent:         &l3bpb.ObjectRef{Name: "parent", Incarnation: []byte{3}},
		Key:            &l3bpb.VsKey{Vip: []byte{192, 0, 2, 20}},
		Scheduler:      scheduler.Enum(),
		SourceBaseIpv4: []byte{192, 0, 2, 30},
		Reals:          &l3bpb.RealList{Members: []*l3bpb.Real{{Key: second.Key}, {Key: first.Key}}},
	}
	body, err := l3bpb.EncodeVirtualServiceExport(service, 64, []l3bpb.AcceptedRealState{
		{Real: first, ConfiguredWeight: 50, AdminEnabled: new(true)},
		{Real: second, ConfiguredWeight: 150, AdminEnabled: new(true)},
	})
	require.NoError(t, err)
	return identity.RealUpdateBase{Token: []byte("current"), Export: body}, first, second
}

// Test_ReconcileRealStates_Continuity verifies that changing order and initial
// weights preserves manual settings, while readdition starts a new lifetime.
func Test_ReconcileRealStates_Continuity(t *testing.T) {
	base, first, second := realUpdateFixture(t, l3bpb.Scheduler_SCHEDULER_WRR)
	service, _, current, err := l3bpb.DecodeVirtualServiceExport(base.Export)
	require.NoError(t, err)
	service.Reals.GetMembers()[0].InitialWeight = new(uint32(0))
	ordered, err := identity.ReconcileRealStates(service, current)
	require.NoError(t, err)
	require.Len(t, ordered, 2)
	require.True(t, proto.Equal(second, ordered[0].Real))
	require.Equal(t, uint32(150), ordered[0].ConfiguredWeight)
	require.True(t, *ordered[0].AdminEnabled)
	require.True(t, proto.Equal(first, ordered[1].Real))
	require.Equal(t, uint32(50), ordered[1].ConfiguredWeight)

	members := service.Reals.GetMembers()
	service.Reals = &l3bpb.RealList{Members: members[1:]}
	remaining, err := identity.ReconcileRealStates(service, ordered)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	service.Reals = &l3bpb.RealList{Members: members}
	readded, err := identity.ReconcileRealStates(service, remaining)
	require.NoError(t, err)
	require.Len(t, readded[0].Real.GetIncarnation(), 32)
	require.NotEqual(t, second.Incarnation, readded[0].Real.GetIncarnation())
	require.False(t, *readded[0].AdminEnabled)
	require.Zero(t, readded[0].ConfiguredWeight)
	require.True(t, proto.Equal(first, readded[1].Real))
	*readded[1].AdminEnabled = false
	readded[1].Real.Incarnation[0]++
	require.True(t, *remaining[0].AdminEnabled)
	require.True(t, proto.Equal(first, remaining[0].Real))
}

// Test_ReconcileRealStates_ExportReplay verifies that reordering preserves a
// disabled real and that only a current token permits an equal replay.
func Test_ReconcileRealStates_ExportReplay(t *testing.T) {
	base, first, second := realUpdateFixture(t, l3bpb.Scheduler_SCHEDULER_HASH)
	request := &l3bpb.UpdateRealServerStateRequest{
		Name:          "vs",
		ExpectedToken: base.Token,
		Targets:       []*l3bpb.SetState{{Real: second, Enabled: new(false)}},
	}
	weighted, err := applyState(base, request)
	require.NoError(t, err)
	service, slots, current, err := l3bpb.DecodeVirtualServiceExport(weighted)
	require.NoError(t, err)
	members := service.Reals.GetMembers()
	members[0], members[1] = members[1], members[0]
	ordered, err := identity.ReconcileRealStates(service, current)
	require.NoError(t, err)
	reordered, err := l3bpb.EncodeVirtualServiceExport(service, slots, ordered)
	require.NoError(t, err)
	require.NotEqual(t, weighted, reordered)
	accepted, _, states, err := l3bpb.DecodeVirtualServiceExport(reordered)
	require.NoError(t, err)
	require.True(t, proto.Equal(first.Key, accepted.Reals.GetMembers()[0].Key))
	require.True(t, proto.Equal(second.Key, accepted.Reals.GetMembers()[1].Key))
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
	base, _, _ := realUpdateFixture(t, l3bpb.Scheduler_SCHEDULER_WLC)
	service, _, current, err := l3bpb.DecodeVirtualServiceExport(base.Export)
	require.NoError(t, err)
	service.Reals = &l3bpb.RealList{Members: service.Reals.GetMembers()[:1]}
	retained, err := identity.ReconcileRealStates(service, current)
	require.NoError(t, err)
	service.Scheduler = l3bpb.Scheduler_SCHEDULER_HASH.Enum()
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
	base, first, second := realUpdateFixture(t, l3bpb.Scheduler_SCHEDULER_HASH)
	original := bytes.Clone(base.Export)
	stale := proto.CloneOf(second)
	stale.Incarnation = []byte("old")
	missing := proto.CloneOf(first)
	missing.Key.DestinationAddress[3]++
	for _, tc := range []struct {
		name  string
		token string
		refs  []*l3bpb.RealRef
		want  codes.Code
	}{
		{"duplicate before token", "stale", []*l3bpb.RealRef{second, stale}, codes.InvalidArgument},
		{"token before lookup", "stale", []*l3bpb.RealRef{missing}, codes.Aborted},
		{"missing before stale", "current", []*l3bpb.RealRef{first, missing, stale}, codes.NotFound},
		{"stale before missing", "current", []*l3bpb.RealRef{first, stale, missing}, codes.Aborted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &l3bpb.UpdateRealServerStateRequest{Name: "vs", ExpectedToken: []byte(tc.token)}
			for _, ref := range tc.refs {
				request.Targets = append(request.Targets, &l3bpb.SetState{Real: ref, Enabled: new(false)})
			}
			candidate, err := applyState(base, request)
			require.Equal(t, tc.want, status.Code(err))
			require.Nil(t, candidate)
			require.Equal(t, original, base.Export)
		})
	}
	request := &l3bpb.UpdateRealServerStateRequest{
		Name:          "vs",
		ExpectedToken: base.Token,
		Targets:       []*l3bpb.SetState{{Real: first, Enabled: new(false)}},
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
	base, first, _ := realUpdateFixture(t, l3bpb.Scheduler_SCHEDULER_WRR)
	state := &l3bpb.UpdateRealServerStateRequest{
		Name:          "vs",
		ExpectedToken: base.Token,
		Targets:       []*l3bpb.SetState{{Real: first, Enabled: new(false)}},
	}
	disabled, err := applyState(base, state)
	require.NoError(t, err)
	base = identity.RealUpdateBase{Token: []byte("disabled"), Export: disabled}
	vs, slots, rows, err := l3bpb.DecodeVirtualServiceExport(disabled)
	require.NoError(t, err)
	rows[0].ConfiguredWeight = 51
	weighted, err := l3bpb.EncodeVirtualServiceExport(vs, slots, rows)
	require.NoError(t, err)
	base = identity.RealUpdateBase{Token: []byte("weighted"), Export: weighted}
	state.ExpectedToken = base.Token
	state.Targets[0].Enabled = new(true)
	candidate, err := applyState(base, state)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, candidate)
}
