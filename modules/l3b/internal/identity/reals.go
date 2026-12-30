package identity

import (
	"bytes"
	"crypto/rand"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// NewToken returns a fresh incarnation or mutation token.
func NewToken() []byte {
	identity := make([]byte, 32)
	rand.Read(identity)
	return identity
}

// RealUpdateBase pairs a topology snapshot with the current real weights.
//
// The publisher must keep the same version current through publication.
type RealUpdateBase struct {
	Token  []byte
	Export []byte
	States []pb.AcceptedRealT
}

// Decode returns read-only real states from the pinned projection when present.
// Operational weights can change without changing the topology export.
func (m RealUpdateBase) Decode() (*pb.VirtualServiceT, uint32, []pb.AcceptedRealT, error) {
	if m.States == nil {
		return pb.DecodeVirtualState(m.Export)
	}
	view, err := pb.DecodeVirtualServiceExport(m.Export)
	if err != nil {
		return nil, 0, nil, err
	}
	return view.Vs(nil).UnPack(), view.ActualSlots(), m.States, nil
}

// EndpointKey distinguishes an absent port from an explicit zero.
type EndpointKey struct {
	address string
	port    uint32
	hasPort bool
}

// Endpoint keys a real by destination address and optional port.
func Endpoint(key *pb.RealKeyT) EndpointKey {
	return EndpointKey{string(key.DestinationAddress), pb.Value(key.Port), key.Port != nil}
}

// IndexRealStates rejects malformed or duplicate accepted endpoints.
func IndexRealStates(reals []pb.AcceptedRealT) (map[EndpointKey]*pb.AcceptedRealT, error) {
	byKey := make(map[EndpointKey]*pb.AcceptedRealT, len(reals))
	for idx := range reals {
		real := &reals[idx]
		if real.Real == nil || real.Real.Validate() != nil || real.AdminEnabled == nil || real.ConfiguredWeight > 16777215 {
			return nil, status.Error(codes.Unavailable, "invalid accepted real state")
		}
		key := Endpoint(real.Real.Key)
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
	next *pb.VirtualServiceT,
	current []pb.AcceptedRealT,
) ([]pb.AcceptedRealT, error) {
	if err := next.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	byKey, err := IndexRealStates(current)
	if err != nil {
		return nil, err
	}
	members := next.Reals.Members
	result := make([]pb.AcceptedRealT, len(members))
	for idx, member := range members {
		if previous := byKey[Endpoint(member.Key)]; previous != nil {
			result[idx] = pb.AcceptedRealT{
				Real:             pb.Clone(previous.Real, pb.GetRootAsRealRef),
				AdminEnabled:     new(*previous.AdminEnabled),
				ConfiguredWeight: previous.ConfiguredWeight,
			}
			continue
		}
		weight := uint32(1)
		if member.InitialWeight != nil {
			weight = pb.Value(member.InitialWeight)
		}
		result[idx] = pb.AcceptedRealT{AdminEnabled: new(pb.Value(member.InitialAdminEnabled)), ConfiguredWeight: weight}
	}
	if err := CheckRealReservation(pb.Value(next.Scheduler), result); err != nil {
		return nil, err
	}
	for idx := range result {
		if result[idx].Real != nil {
			continue
		}
		result[idx].Real = &pb.RealRefT{Key: pb.Clone(members[idx].Key, pb.GetRootAsRealKey), Incarnation: NewToken()}
	}
	return result, nil
}

// ApplyRealUpdate applies validated administrative targets to one accepted version.
func ApplyRealUpdate(base RealUpdateBase, name string, token []byte, states []*pb.SetStateT) ([]byte, error) {
	service, slots, reals, err := base.Decode()
	if err != nil || len(base.Token) == 0 || len(base.Token) > 256 ||
		service.Name != name || service.Validate() != nil ||
		len(service.Reals.Members) != len(reals) {
		return nil, status.Error(codes.Unavailable, "inconsistent accepted virtual service")
	}
	// Replace flags on private rows, never on a published projection.
	reals = slices.Clone(reals)
	byKey, err := IndexRealStates(reals)
	if err != nil {
		return nil, err
	}
	for _, member := range service.Reals.Members {
		if byKey[Endpoint(member.Key)] == nil {
			return nil, status.Error(codes.Unavailable, "accepted membership differs from real state")
		}
	}
	if !bytes.Equal(token, base.Token) {
		return nil, status.Error(codes.Aborted, "stale virtual service token")
	}
	changed := false
	for idx, change := range states {
		target := change.Real
		real := byKey[Endpoint(target.Key)]
		if real == nil {
			return nil, status.Errorf(codes.NotFound, "targets[%d]: real not found", idx)
		}
		if !bytes.Equal(real.Real.Incarnation, target.Incarnation) {
			return nil, status.Errorf(codes.Aborted, "targets[%d]: stale real incarnation", idx)
		}
		if *real.AdminEnabled != pb.Value(change.Enabled) {
			real.AdminEnabled = new(pb.Value(change.Enabled))
			changed = true
		}
	}
	if err := CheckRealReservation(pb.Value(service.Scheduler), reals); err != nil {
		return nil, err
	}
	if !changed {
		return nil, nil
	}
	candidate, err := pb.EncodeVirtualState(service, slots, reals)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "cannot encode virtual service")
	}
	return candidate, nil
}

// CheckRealReservation counts all administratively enabled weights against
// the HASH or WRR reservation, regardless of health.
func CheckRealReservation(scheduler pb.Scheduler, reals []pb.AcceptedRealT) error {
	if scheduler == pb.SchedulerWlc {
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
