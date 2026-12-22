package l3boperator_test

import (
	"context"
	"encoding/hex"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type quorumRead struct {
	*servingClient
	healthy   [2]bool
	selection bool
}

func (m quorumRead) GetVirtualServiceStatus(ctx context.Context, req *pb.GetVirtualServiceStatusRequest, opts ...grpc.CallOption) (*pb.GetVirtualServiceStatusResponse, error) {
	r, err := m.servingClient.GetVirtualServiceStatus(ctx, req, opts...)
	if err != nil {
		return nil, err
	}
	i := m.virtual - 1
	row := r.Page.Reals[0]
	row.HealthEligible = &m.healthy[i]
	row.AdminEnabled = new(m.selection)
	row.EffectiveEnabled = new(m.selection && m.healthy[i])
	row.SelectorWeight = new(uint32(0))
	if row.GetEffectiveEnabled() {
		row.SelectorWeight = new(uint32(1))
	}
	row.DeadlineMs = nil
	if m.healthy[i] {
		row.DeadlineMs = new(uint64(42))
	}
	for _, g := range r.Page.VsState.Readiness {
		if g.Scope == pb.ReadinessScope_READINESS_SCOPE_SELECTION || g.Scope == pb.ReadinessScope_READINESS_SCOPE_SERVING {
			g.Ready = &m.selection
		}
		if m.fault == "bound fallback" && (g.Scope == pb.ReadinessScope_READINESS_SCOPE_WLC || g.Scope == pb.ReadinessScope_READINESS_SCOPE_SERVING) {
			g.Ready = new(false)
			r.Page.VsState.Wlc.Freshness = pb.WlcFreshness_WLC_FRESHNESS_FALLBACK
			r.Page.VsState.Wlc.Applicable = new(false)
		}
	}
	return r, nil
}

func TestQuorumBoundWLCFallback(t *testing.T) {
	var q op.Quorum
	target := servingFixture()
	target.Services[0].Scheduler = pb.Scheduler_SCHEDULER_WLC
	vs := target.Services[0]
	policy := op.QuorumPolicy{Threshold: 10, Hysteresis: 2, Weights: map[string]map[string]uint64{
		hex.EncodeToString(vs.Ref.Incarnation): {
			hex.EncodeToString(vs.Reals[0].Incarnation): 3,
			hex.EncodeToString(vs.Reals[1].Incarnation): 9,
		},
	}}
	check := func(healthy [2]bool, fault string) bool {
		client := quorumRead{&servingClient{t: t, target: target, fault: fault}, healthy, healthy[0] || healthy[1]}
		_, err := q.Check(t.Context(), client, target, policy, func() uint64 { return 41 })
		return err == nil
	}
	require.True(t, check([2]bool{true, true}, ""))
	require.False(t, check([2]bool{true, true}, "bound fallback"))
	require.False(t, check([2]bool{}, "bound fallback"))
	require.False(t, check([2]bool{false, true}, ""))
	require.True(t, check([2]bool{true, true}, ""))
}

func TestQuorumReturnToBand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		middle [2]bool
		up     bool
	}{
		{"no healthy real", [2]bool{false, false}, false},
		{"below lower threshold", [2]bool{true, false}, false},
		{"admin disable only", [2]bool{true, true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var q op.Quorum
			target := servingFixture()
			vs := target.Services[0]
			key := hex.EncodeToString(vs.Ref.Incarnation)
			policy := op.QuorumPolicy{Threshold: 10, Hysteresis: 2, Weights: map[string]map[string]uint64{
				key: {hex.EncodeToString(vs.Reals[0].Incarnation): 2, hex.EncodeToString(vs.Reals[1].Incarnation): 10},
			}}
			check := func(healthy [2]bool, selection bool) bool {
				t.Helper()
				client := quorumRead{&servingClient{t: t, target: target}, healthy, selection}
				until, err := q.Check(t.Context(), client, target, policy, func() uint64 { return 41 })
				if err != nil {
					require.Zero(t, until)
					return false
				}
				require.EqualValues(t, 42, until)
				return true
			}
			require.True(t, check([2]bool{true, true}, true))
			require.False(t, check(tc.middle, false))
			require.Equal(t, tc.up, check([2]bool{false, true}, true))
			require.True(t, check([2]bool{true, true}, true))
			q.ObserveMembership([]string{vs.Ref.Name})
			require.True(t, check([2]bool{false, true}, true))
			q.ObserveMembership([]string{vs.Ref.Name, "unreachable"})
			q.ObserveMembership([]string{vs.Ref.Name})
			require.False(t, check([2]bool{false, true}, true))
		})
	}
}

func TestQuorumStaticBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name            string
		q, h, a, b, now uint64
		ok              bool
	}{
		{"Q01", 0, 0, 0, 1, 41, true},
		{"Q07", 10, 2, 5, 6, 41, false},
		{"Q08", 10, 2, 5, 7, 41, true},
		{"Q31", 1 << 32, 0, math.MaxUint32, 1, 41, true},
		{"Q32", math.MaxUint64, 0, math.MaxUint64 - 1, 1, 41, true},
		{"Q33", 10, 0, math.MaxUint64, 1, 41, false},
		{"Q34", math.MaxUint64, 1, 1, 0, 41, false},
		{"Q35", 10, 10, 0, 0, 41, false},
		{"expiry", 10, 2, 5, 7, 42, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := servingFixture()
			client := quorumRead{&servingClient{t: t, target: target}, [2]bool{true, true}, true}
			policy := op.QuorumPolicy{Threshold: tc.q, Hysteresis: tc.h, Weights: map[string]map[string]uint64{
				"7673": {"61": tc.a, "62": tc.b},
			}}
			var q op.Quorum
			until, err := q.Check(t.Context(), client, target, policy, func() uint64 { return tc.now })
			if tc.ok {
				require.NoError(t, err)
				require.EqualValues(t, 42, until)
			} else {
				require.Error(t, err)
				require.Zero(t, until)
			}
		})
	}
}

func TestCheckerWeightPresenceV2(t *testing.T) {
	for _, weight := range []*uint32{nil, new(uint32(0)), new(uint32(12))} {
		vs := servingFixture().Services[0]
		check := &pb.CheckerEvidence{Vs: vs.Ref, Real: vs.Reals[0], CheckerId: []byte("C"), QuorumWeight: weight}
		wire, err := proto.Marshal(check)
		require.NoError(t, err)
		var got pb.CheckerEvidence
		require.NoError(t, proto.Unmarshal(wire, &got))
		require.Equal(t, weight, got.QuorumWeight)
	}
}
