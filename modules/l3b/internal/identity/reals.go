package identity

import (
	"bytes"
	"crypto/rand"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// NewToken returns a fresh incarnation or mutation token.
func NewToken() []byte {
	identity := make([]byte, 32)
	rand.Read(identity)
	return identity
}

// RealUpdateBase is the accepted export and token held by the owning publisher.
//
// The publisher must keep the same version current through publication.
type RealUpdateBase struct {
	Token  []byte
	Export []byte
}

// EndpointKey distinguishes an absent port from an explicit zero.
type EndpointKey struct {
	address string
	port    uint32
	hasPort bool
}

// Endpoint keys a real by destination address and optional port.
func Endpoint(key *l3bpb.RealKey) EndpointKey {
	return EndpointKey{string(key.GetDestinationAddress()), key.GetPort(), key.Port != nil}
}

// IndexRealStates rejects malformed or duplicate accepted endpoints.
func IndexRealStates(reals []l3bpb.AcceptedRealState) (map[EndpointKey]*l3bpb.AcceptedRealState, error) {
	byKey := make(map[EndpointKey]*l3bpb.AcceptedRealState, len(reals))
	for idx := range reals {
		real := &reals[idx]
		if real.Real == nil || real.Real.Validate() != nil || real.AdminEnabled == nil || real.ConfiguredWeight > 16777215 {
			return nil, status.Error(codes.Unavailable, "invalid accepted real state")
		}
		key := Endpoint(real.Real.GetKey())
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
) ([]l3bpb.AcceptedRealState, error) {
	if err := next.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	byKey, err := IndexRealStates(current)
	if err != nil {
		return nil, err
	}
	members := next.GetReals().GetMembers()
	result := make([]l3bpb.AcceptedRealState, len(members))
	for idx, member := range members {
		if previous := byKey[Endpoint(member.GetKey())]; previous != nil {
			result[idx] = l3bpb.AcceptedRealState{
				Real:             proto.CloneOf(previous.Real),
				AdminEnabled:     new(*previous.AdminEnabled),
				ConfiguredWeight: previous.ConfiguredWeight,
			}
			continue
		}
		weight := uint32(1)
		if member.InitialWeight != nil {
			weight = member.GetInitialWeight()
		}
		result[idx] = l3bpb.AcceptedRealState{AdminEnabled: new(member.GetInitialAdminEnabled()), ConfiguredWeight: weight}
	}
	if err := checkRealReservation(next.GetScheduler(), result); err != nil {
		return nil, err
	}
	for idx := range result {
		if result[idx].Real != nil {
			continue
		}
		result[idx].Real = &l3bpb.RealRef{Key: proto.CloneOf(members[idx].GetKey()), Incarnation: NewToken()}
	}
	return result, nil
}

// ApplyRealUpdate applies validated administrative targets to one accepted version.
func ApplyRealUpdate(base RealUpdateBase, name string, token []byte, states []*l3bpb.SetState) ([]byte, error) {
	service, slots, reals, err := l3bpb.DecodeVirtualServiceExport(base.Export)
	if err != nil || len(base.Token) == 0 || len(base.Token) > 256 ||
		service.GetName() != name || service.Validate() != nil ||
		len(service.GetReals().GetMembers()) != len(reals) {
		return nil, status.Error(codes.Unavailable, "inconsistent accepted virtual service")
	}
	byKey, err := IndexRealStates(reals)
	if err != nil {
		return nil, err
	}
	for _, member := range service.GetReals().GetMembers() {
		if byKey[Endpoint(member.GetKey())] == nil {
			return nil, status.Error(codes.Unavailable, "accepted membership differs from real state")
		}
	}
	if !bytes.Equal(token, base.Token) {
		return nil, status.Error(codes.Aborted, "stale virtual service token")
	}
	// Only the freshly decoded copy is edited. Resolve in request order.
	for idx, change := range states {
		target := change.GetReal()
		real := byKey[Endpoint(target.GetKey())]
		if real == nil {
			return nil, status.Errorf(codes.NotFound, "targets[%d]: real not found", idx)
		}
		if !bytes.Equal(real.Real.GetIncarnation(), target.GetIncarnation()) {
			return nil, status.Errorf(codes.Aborted, "targets[%d]: stale real incarnation", idx)
		}
		real.AdminEnabled = new(change.GetEnabled())
	}
	if err := checkRealReservation(service.GetScheduler(), reals); err != nil {
		return nil, err
	}
	candidate, err := l3bpb.EncodeVirtualServiceExport(service, slots, reals)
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
