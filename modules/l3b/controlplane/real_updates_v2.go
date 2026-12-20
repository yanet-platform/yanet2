package l3b

import (
	"bytes"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// RealUpdateBase is the accepted export and token held by the owning publisher.
//
// The publisher must keep the same version current through publication.
type RealUpdateBase struct {
	Token  []byte
	Export []byte
}

// ApplyState returns one replacement export, or nil for a valid no-op.
func (m RealUpdateBase) ApplyState(request *l3bpb.UpdateRealServerStateRequest) ([]byte, error) {
	if err := request.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return applyRealUpdates(m, request.GetName(), request.GetExpectedToken(), request.GetTargets(), nil)
}

// ApplyWeight returns one replacement export, or nil for a valid no-op.
func (m RealUpdateBase) ApplyWeight(request *l3bpb.UpdateRealServerWeightRequest) ([]byte, error) {
	if err := request.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return applyRealUpdates(m, request.GetName(), request.GetExpectedToken(), nil, request.GetTargets())
}

type endpointKey struct {
	address string
	port    uint32
	hasPort bool
}

func endpoint(key *l3bpb.RealKey) endpointKey {
	return endpointKey{string(key.GetDestinationAddress()), key.GetPort(), key.Port != nil}
}

func indexRealStates(reals []l3bpb.AcceptedRealState) (map[endpointKey]*l3bpb.AcceptedRealState, error) {
	byKey := make(map[endpointKey]*l3bpb.AcceptedRealState, len(reals))
	for idx := range reals {
		real := &reals[idx]
		if real.Real == nil || real.Real.Validate() != nil || real.AdminEnabled == nil || real.ConfiguredWeight > 16777215 {
			return nil, status.Error(codes.Unavailable, "invalid accepted real state")
		}
		key := endpoint(real.Real.GetKey())
		if byKey[key] != nil {
			return nil, status.Error(codes.Unavailable, "duplicate accepted real key")
		}
		byKey[key] = real
	}
	return byKey, nil
}

// ReconcileRealStates returns administrative state in the proposed member order.
//
// The publisher supplies the complete current set, empty on creation, and
// issues a fresh incarnation only for keys absent from that set.
func ReconcileRealStates(
	next *l3bpb.VirtualService,
	current []l3bpb.AcceptedRealState,
	issue func() ([]byte, error),
) ([]l3bpb.AcceptedRealState, error) {
	if err := next.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	byKey, err := indexRealStates(current)
	if err != nil {
		return nil, err
	}
	members := next.GetReals().GetMembers()
	result := make([]l3bpb.AcceptedRealState, len(members))
	for idx, member := range members {
		if previous := byKey[endpoint(member.GetKey())]; previous != nil {
			result[idx] = l3bpb.AcceptedRealState{
				Real:             proto.CloneOf(previous.Real),
				AdminEnabled:     new(*previous.AdminEnabled),
				ConfiguredWeight: previous.ConfiguredWeight,
				NativeWeight:     previous.NativeWeight,
			}
			continue
		}
		result[idx] = l3bpb.AcceptedRealState{AdminEnabled: new(false), ConfiguredWeight: initialWeight(member)}
	}
	if err := checkRealReservation(next.GetScheduler(), result); err != nil {
		return nil, err
	}
	for idx := range result {
		if result[idx].Real != nil {
			continue
		}
		if issue == nil {
			return nil, status.Error(codes.Unavailable, "real incarnation issuer unavailable")
		}
		identity, err := issue()
		if err != nil {
			return nil, err
		}
		if len(identity) == 0 || len(identity) > 256 {
			return nil, status.Error(codes.Unavailable, "invalid new real incarnation")
		}
		result[idx].Real = &l3bpb.RealRef{Key: proto.CloneOf(members[idx].GetKey()), Incarnation: bytes.Clone(identity)}
	}
	return result, nil
}

func initialWeight(member *l3bpb.Real) uint32 {
	if member.InitialWeight != nil {
		return member.GetInitialWeight()
	}
	return 1
}

func applyRealUpdates(base RealUpdateBase, name string, token []byte, states []*l3bpb.SetState, weights []*l3bpb.SetWeight) ([]byte, error) {
	service, slots, reals, err := l3bpb.DecodeRetainedVirtualService(base.Export)
	if err != nil || len(base.Token) == 0 || len(base.Token) > 256 ||
		service.GetName() != name || service.Validate() != nil ||
		len(service.GetReals().GetMembers()) != len(reals) {
		return nil, status.Error(codes.Unavailable, "inconsistent accepted virtual service")
	}
	byKey, err := indexRealStates(reals)
	if err != nil {
		return nil, err
	}
	for _, member := range service.GetReals().GetMembers() {
		real := byKey[endpoint(member.GetKey())]
		if real == nil {
			return nil, status.Error(codes.Unavailable, "accepted membership differs from real state")
		}
	}
	if !bytes.Equal(token, base.Token) {
		return nil, status.Error(codes.Aborted, "stale virtual service token")
	}
	// Only the freshly decoded copy is edited. Resolve in request order.
	for idx := range len(states) + len(weights) {
		var target *l3bpb.RealRef
		if idx < len(states) {
			target = states[idx].GetReal()
		} else {
			target = weights[idx-len(states)].GetReal()
		}
		real := byKey[endpoint(target.GetKey())]
		if real == nil {
			return nil, status.Errorf(codes.NotFound, "targets[%d]: real not found", idx)
		}
		if !bytes.Equal(real.Real.GetIncarnation(), target.GetIncarnation()) {
			return nil, status.Errorf(codes.Aborted, "targets[%d]: stale real incarnation", idx)
		}
		if idx < len(states) {
			real.AdminEnabled = new(states[idx].GetEnabled())
		} else {
			weight := weights[idx-len(states)]
			if len(states) == 0 {
				real.NativeWeight = nil
				real.ConfiguredWeight = weight.GetWeight()
			} else {
				if real.NativeWeight != nil {
					real.ConfiguredWeight = *real.NativeWeight
					real.NativeWeight = nil
				}
				if weight.Weight != nil && weight.GetWeight() != real.ConfiguredWeight {
					real.NativeWeight = new(real.ConfiguredWeight)
					real.ConfiguredWeight = weight.GetWeight()
				}
			}
		}
	}
	if err := checkRealReservation(service.GetScheduler(), reals); err != nil {
		return nil, err
	}
	candidate, err := l3bpb.EncodeRetainedVirtualService(service, slots, reals)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "cannot encode virtual service")
	}
	if bytes.Equal(candidate, base.Export) {
		return nil, nil
	}
	return candidate, nil
}

func checkRealReservation(scheduler l3bpb.Scheduler, reals []l3bpb.AcceptedRealState) error {
	if scheduler == l3bpb.Scheduler_SCHEDULER_WLC {
		return nil
	}
	var total uint64
	for _, real := range reals {
		if *real.AdminEnabled {
			total += uint64(real.ConfiguredWeight)
		}
	}
	if total > 100*uint64(len(reals)) {
		return status.Error(codes.InvalidArgument, "enabled weights exceed selector reservation")
	}
	return nil
}
