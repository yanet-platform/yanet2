package l3boperator_test

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type dynamicQuorumReader struct {
	*servingClient
	observation *pb.QuorumObservation
}

func (m dynamicQuorumReader) GetVirtualServiceStatus(ctx context.Context, req *pb.GetVirtualServiceStatusRequest, opts ...grpc.CallOption) (*pb.GetVirtualServiceStatusResponse, error) {
	result, err := m.servingClient.GetVirtualServiceStatus(ctx, req, opts...)
	if err == nil && len(req.Cursor) != 0 {
		result.Page.Reals[0].Quorum = m.observation
	}
	return result, err
}

func TestDynamicWeightBoundaries(t *testing.T) {
	target := servingFixture()
	vs := target.Services[0]
	key := hex.EncodeToString(vs.Ref.Incarnation)
	a := hex.EncodeToString(vs.Reals[0].Incarnation)
	b := hex.EncodeToString(vs.Reals[1].Incarnation)
	source := op.QuorumSource{Assignment: "edge", Checker: "http", Revision: "r1"}
	policy := func() op.QuorumPolicy {
		return op.QuorumPolicy{
			Threshold:  10,
			Hysteresis: 2,
			Weights:    map[string]map[string]uint64{key: {a: 0}},
			Dynamic:    map[string]map[string]op.QuorumSource{key: {b: source}},
		}
	}
	value := func(weight uint32) *pb.QuorumObservation {
		return &pb.QuorumObservation{
			AssignmentId:   []byte(source.Assignment),
			ConfigRevision: []byte(source.Revision),
			CheckerId:      []byte(source.Checker),
			Weight:         &weight,
			DeadlineMs:     new(uint64(40)),
		}
	}
	check := func(t *testing.T, q *op.Quorum, p op.QuorumPolicy, observation *pb.QuorumObservation, now, want uint64) {
		t.Helper()
		reader := dynamicQuorumReader{
			servingClient: &servingClient{t: t, target: target},
			observation:   observation,
		}
		until, err := q.Check(t.Context(), reader, target, p, func() uint64 { return now })
		if want == 0 {
			require.ErrorIs(t, err, op.ErrIncomplete)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, want, until)
	}
	t.Run("weight expires before health", func(t *testing.T) {
		var q op.Quorum
		check(t, &q, policy(), value(12), 39, 40)
		check(t, &q, policy(), value(12), 40, 0)
		check(t, &q, policy(), value(12), 41, 0)
	})
	t.Run("health expires before weight", func(t *testing.T) {
		var q op.Quorum
		obs := value(12)
		obs.DeadlineMs = new(uint64(50))
		check(t, &q, policy(), obs, 41, 42)
		check(t, &q, policy(), obs, 42, 0)
	})
	t.Run("explicit zero resets hysteresis", func(t *testing.T) {
		var q op.Quorum
		for idx, step := range []struct {
			weight uint32
			until  uint64
		}{{12, 40}, {8, 40}, {0, 0}, {10, 0}, {12, 40}} {
			check(t, &q, policy(), value(step.weight), uint64(idx+1), step.until)
		}
	})
	for _, fault := range []string{"no observation", "no value", "no weight", "no deadline", "old revision", "next revision", "other checker", "other assignment", "two sources", "static fallback"} {
		t.Run(fault, func(t *testing.T) {
			var q op.Quorum
			p := policy()
			check(t, &q, p, value(12), 1, 40)
			obs := value(12)
			switch fault {
			case "no observation":
				obs = nil
			case "no value":
				obs.Weight, obs.DeadlineMs = nil, nil
			case "no weight":
				obs.Weight = nil
			case "no deadline":
				obs.DeadlineMs = nil
			case "old revision":
				obs.ConfigRevision = []byte("r0")
			case "next revision":
				obs.ConfigRevision = []byte("r2")
			case "other checker":
				obs.CheckerId = []byte("tcp")
			case "other assignment":
				obs.AssignmentId = []byte("old")
			case "two sources":
				p.Weights[key][b] = 12
			case "static fallback":
				delete(p.Dynamic[key], b)
				p.Weights[key][b] = 12
				obs.Weight, obs.DeadlineMs = nil, nil
			}
			check(t, &q, p, obs, 2, 0)
		})
	}
}
