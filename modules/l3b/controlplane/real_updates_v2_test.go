package l3b_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// realUpdateFixture fills the reservation with an absent and a zero port.
func realUpdateFixture(t *testing.T, scheduler l3bpb.Scheduler) (l3b.RealUpdateBase, *l3bpb.RealRef, *l3bpb.RealRef) {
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
	return l3b.RealUpdateBase{Token: []byte("current"), Export: body}, first, second
}

func Test_RetainedVirtualService_Override(t *testing.T) {
	base, _, _ := realUpdateFixture(t, l3bpb.Scheduler_SCHEDULER_HASH)
	service, slots, states, err := l3bpb.DecodeVirtualServiceExport(base.Export)
	require.NoError(t, err)
	states[0].NativeWeight = new(uint32(0))
	states[0], states[1] = states[1], states[0]
	record, err := l3bpb.EncodeRetainedVirtualService(service, slots, states)
	require.NoError(t, err)
	_, _, restored, err := l3bpb.DecodeRetainedVirtualService(record)
	require.NoError(t, err)
	require.Equal(t, new(uint32(0)), restored[0].NativeWeight)
	require.Nil(t, restored[1].NativeWeight)
	public, err := l3bpb.EncodeVirtualServiceExport(service, slots, restored)
	require.NoError(t, err)
	require.Equal(t, base.Export, public)
	_, _, _, err = l3bpb.DecodeVirtualServiceExport(record)
	require.Error(t, err)
}

// Test_ReconcileRealStates_Continuity verifies that changing order and initial
// weights preserves manual settings, while readdition starts a new lifetime.
func Test_ReconcileRealStates_Continuity(t *testing.T) {
	base, first, second := realUpdateFixture(t, l3bpb.Scheduler_SCHEDULER_WRR)
	service, _, current, err := l3bpb.DecodeVirtualServiceExport(base.Export)
	require.NoError(t, err)
	service.Reals.Members[0].InitialWeight = new(uint32(0))
	ordered, err := l3b.ReconcileRealStates(service, current, nil)
	require.NoError(t, err)
	require.Len(t, ordered, 2)
	require.True(t, proto.Equal(second, ordered[0].Real))
	require.Equal(t, uint32(150), ordered[0].ConfiguredWeight)
	require.True(t, *ordered[0].AdminEnabled)
	require.True(t, proto.Equal(first, ordered[1].Real))
	require.Equal(t, uint32(50), ordered[1].ConfiguredWeight)

	members := service.Reals.Members
	service.Reals.Members = members[1:]
	remaining, err := l3b.ReconcileRealStates(service, ordered, nil)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	service.Reals.Members = members
	readded, err := l3b.ReconcileRealStates(service, remaining, func() ([]byte, error) {
		return []byte{3}, nil
	})
	require.NoError(t, err)
	require.Equal(t, []byte{3}, readded[0].Real.GetIncarnation())
	require.False(t, *readded[0].AdminEnabled)
	require.Zero(t, readded[0].ConfiguredWeight)
	require.True(t, proto.Equal(first, readded[1].Real))
	*readded[1].AdminEnabled = false
	readded[1].Real.Incarnation[0]++
	require.True(t, *remaining[0].AdminEnabled)
	require.True(t, proto.Equal(first, remaining[0].Real))
}

// Test_ReconcileRealStates_ExportReplay verifies that reordering preserves a
// manual weight and that only a current token permits an equal replay.
func Test_ReconcileRealStates_ExportReplay(t *testing.T) {
	base, first, second := realUpdateFixture(t, l3bpb.Scheduler_SCHEDULER_HASH)
	request := &l3bpb.UpdateRealServerWeightRequest{
		Name:          "vs",
		ExpectedToken: base.Token,
		Targets:       []*l3bpb.SetWeight{{Real: second, Weight: new(uint32(7))}},
	}
	weighted, err := base.ApplyWeight(request)
	require.NoError(t, err)
	service, slots, current, err := l3bpb.DecodeVirtualServiceExport(weighted)
	require.NoError(t, err)
	members := service.Reals.Members
	members[0], members[1] = members[1], members[0]
	ordered, err := l3b.ReconcileRealStates(service, current, nil)
	require.NoError(t, err)
	reordered, err := l3bpb.EncodeVirtualServiceExport(service, slots, ordered)
	require.NoError(t, err)
	require.NotEqual(t, weighted, reordered)
	accepted, _, states, err := l3bpb.DecodeVirtualServiceExport(reordered)
	require.NoError(t, err)
	require.True(t, proto.Equal(first.Key, accepted.Reals.Members[0].Key))
	require.True(t, proto.Equal(second.Key, accepted.Reals.Members[1].Key))
	require.Equal(t, uint32(50), states[0].ConfiguredWeight)
	require.Equal(t, uint32(7), states[1].ConfiguredWeight)

	next := l3b.RealUpdateBase{Token: []byte("reordered"), Export: reordered}
	replay, err := next.ApplyWeight(request)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Nil(t, replay)
	request.ExpectedToken = next.Token
	replay, err = next.ApplyWeight(request)
	require.NoError(t, err)
	require.Nil(t, replay)
}

// Test_ReconcileRealStates_Admission verifies that removal cannot shrink the
// reservation below the retained weights and issuance failures return no rows.
func Test_ReconcileRealStates_Admission(t *testing.T) {
	base, _, _ := realUpdateFixture(t, l3bpb.Scheduler_SCHEDULER_WLC)
	service, _, current, err := l3bpb.DecodeVirtualServiceExport(base.Export)
	require.NoError(t, err)
	service.Reals.Members = service.Reals.Members[:1]
	retained, err := l3b.ReconcileRealStates(service, current, nil)
	require.NoError(t, err)
	service.Scheduler = l3bpb.Scheduler_SCHEDULER_HASH.Enum()
	result, err := l3b.ReconcileRealStates(service, retained, nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, result)
	result, err = l3b.ReconcileRealStates(service, nil, func() ([]byte, error) {
		return []byte{4}, nil
	})
	require.NoError(t, err)
	require.Equal(t, uint32(1), result[0].ConfiguredWeight)
	require.False(t, *result[0].AdminEnabled)
	result, err = l3b.ReconcileRealStates(service, nil, func() ([]byte, error) {
		return nil, status.Error(codes.ResourceExhausted, "no identities available")
	})
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Nil(t, result)
}

// Test_RealUpdateBase_FinalWeightReservation verifies that only the final
// weights count and the fixed reservation does not apply to WLC.
func Test_RealUpdateBase_FinalWeightReservation(t *testing.T) {
	for _, scheduler := range []l3bpb.Scheduler{l3bpb.Scheduler_SCHEDULER_WRR, l3bpb.Scheduler_SCHEDULER_HASH, l3bpb.Scheduler_SCHEDULER_WLC} {
		t.Run(scheduler.String(), func(t *testing.T) {
			base, first, second := realUpdateFixture(t, scheduler)
			original := bytes.Clone(base.Export)
			request := &l3bpb.UpdateRealServerWeightRequest{Name: "vs", ExpectedToken: base.Token, Targets: []*l3bpb.SetWeight{
				{Real: first, Weight: proto.Uint32(200)},
				{Real: second, Weight: proto.Uint32(0)},
			}}
			candidate, err := base.ApplyWeight(request)
			require.NoError(t, err)
			require.Equal(t, original, base.Export)
			service, slots, states, err := l3bpb.DecodeVirtualServiceExport(candidate)
			require.NoError(t, err)
			before, _, _, err := l3bpb.DecodeVirtualServiceExport(original)
			require.NoError(t, err)
			require.True(t, proto.Equal(before, service))
			require.Equal(t, uint32(64), slots)
			require.Equal(t, uint32(200), states[0].ConfiguredWeight)
			require.Zero(t, states[1].ConfiguredWeight)
			request.Targets = request.Targets[:1]
			candidate, err = base.ApplyWeight(request)
			if scheduler == l3bpb.Scheduler_SCHEDULER_WLC {
				require.NoError(t, err)
				require.NotEmpty(t, candidate)
			} else {
				require.Equal(t, codes.InvalidArgument, status.Code(err))
				require.Nil(t, candidate)
			}
		})
	}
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
			candidate, err := base.ApplyState(request)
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
	candidate, err := base.ApplyState(request)
	require.NoError(t, err)
	require.NotEmpty(t, candidate)
	base.Export = candidate
	replay, err := base.ApplyState(request)
	require.NoError(t, err)
	require.Nil(t, replay)
	request.ExpectedToken = []byte("previous")
	replay, err = base.ApplyState(request)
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
	disabled, err := base.ApplyState(state)
	require.NoError(t, err)
	base = l3b.RealUpdateBase{Token: []byte("disabled"), Export: disabled}
	weighted, err := base.ApplyWeight(&l3bpb.UpdateRealServerWeightRequest{
		Name:          "vs",
		ExpectedToken: base.Token,
		Targets:       []*l3bpb.SetWeight{{Real: first, Weight: proto.Uint32(51)}},
	})
	require.NoError(t, err)
	base = l3b.RealUpdateBase{Token: []byte("weighted"), Export: weighted}
	state.ExpectedToken = base.Token
	state.Targets[0].Enabled = new(true)
	candidate, err := base.ApplyState(state)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, candidate)
}
