package l3b

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"strings"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

type checkerKey struct {
	Real endpointKey
	ID   string
}

type checkerState struct {
	Weight              uint32
	WeightUntil         uint64
	Timeout, MaxAge     uint32
	Retries, Failures   uint16
	Probe               string
	Completed, Deadline uint64
	Eligible            bool
}

type observationReceipt struct {
	Digest  [32]byte
	Outcome *pb.HealthOutcome
}

type healthStream struct {
	Sources                            map[endpointKey]string
	ID, Username, VS, Revision, Domain string
	Lease                              uint32
	Required                           []checkerKey
	Checks                             map[checkerKey]checkerState
	Activation, Stream                 []byte
	Opened, Deadline, Sequence         uint64
	Gap                                bool
	Receipts                           map[uint64]observationReceipt
}

func configureHealth(assignments []HealthAssignment) (map[string]*healthStream, error) {
	streams := map[string]*healthStream{}
	if len(assignments) == 0 {
		return streams, nil
	}
	domain, err := objectshm.ClockDomain()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, assignment := range assignments {
		if assignment.ID == "" || len(assignment.ID) > 256 || seen[assignment.ID] || streams[assignment.VS] != nil ||
			pb.ValidateObjectName(assignment.VS) != nil || strings.TrimSpace(assignment.Username) == "" ||
			assignment.Revision == "" || len(assignment.Revision) > 256 || assignment.ClockDomain != domain || assignment.LeaseMs == 0 || len(assignment.Checks) == 0 {
			return nil, fmt.Errorf("invalid or duplicate L3B health assignment %q", assignment.ID)
		}
		seen[assignment.ID] = true
		stream := &healthStream{ID: assignment.ID, Username: assignment.Username, VS: assignment.VS, Revision: assignment.Revision, Domain: domain, Lease: assignment.LeaseMs, Checks: map[checkerKey]checkerState{}}
		stream.Sources = map[endpointKey]string{}
		for _, check := range assignment.Checks {
			address, err := netip.ParseAddr(check.Address)
			key := &pb.RealKey{DestinationAddress: address.AsSlice()}
			if check.Port != nil {
				key.Port = new(uint32(*check.Port))
			}
			checker := checkerKey{Real: endpoint(key), ID: check.ID}
			timeout := uint32(500)
			if check.AttemptTimeoutMs != nil {
				timeout = *check.AttemptTimeoutMs
			}
			if err != nil || address.Zone() != "" || key.Validate() != nil || check.ID == "" || len(check.ID) > 256 || check.Retries == nil || timeout == 0 || check.MaxAgeMs == 0 || stream.Checks[checker].MaxAge != 0 {
				return nil, fmt.Errorf("invalid or duplicate checker %q for %q", check.ID, assignment.VS)
			}
			if check.QuorumSource {
				if stream.Sources[checker.Real] != "" {
					return nil, fmt.Errorf("multiple quorum sources for %q in %q", check.Address, assignment.VS)
				}
				stream.Sources[checker.Real] = check.ID
			}
			stream.Required = append(stream.Required, checker)
			stream.Checks[checker] = checkerState{Timeout: timeout, MaxAge: check.MaxAgeMs, Retries: uint16(*check.Retries)}
		}
		streams[assignment.VS] = stream
	}
	return streams, nil
}

// Every attachment owns a fresh assignment table and key. A readded real
// changes the activation even when its address and configuration recur.
func (m *ModulePublisher) activation(instance uint32, stream *healthStream, incarnation []byte, reals map[endpointKey]*pb.AcceptedRealState) []byte {
	if stream == nil {
		return nil
	}
	digest := hmac.New(sha256.New, m.cursorKey)
	digest.Write(binary.BigEndian.AppendUint32([]byte("health-activation:"), instance))
	digest.Write(incarnation)
	digest.Write([]byte(stream.ID))
	for _, checker := range stream.Required {
		state := reals[checker.Real]
		if state == nil || len(state.Real.GetIncarnation()) != 32 {
			return nil
		}
		digest.Write(state.Real.GetIncarnation())
	}
	return digest.Sum(nil)
}

func (m *healthStream) Deadlines(now uint64) map[endpointKey]uint64 {
	deadlines := map[endpointKey]uint64{}
	if m == nil || m.Sequence == 0 || now >= m.Deadline {
		return deadlines
	}
	for key, check := range m.Checks {
		deadline, ok := deadlines[key.Real]
		if !ok {
			deadline = m.Deadline
		}
		if !check.Eligible || now >= check.Deadline {
			deadline = 0
		}
		deadlines[key.Real] = min(deadline, check.Deadline)
	}
	return deadlines
}

func (m *healthStream) Observe(checks []*pb.CheckerEvidence, incarnation []byte, states []pb.AcceptedRealState, now uint64) error {
	if len(checks) == 0 {
		return nil
	}
	reals, err := indexRealStates(states)
	if err != nil {
		return status.Error(codes.Unavailable, "inconsistent real identities")
	}
	// Only a candidate with new evidence needs a private copy of checker history.
	m.Checks = maps.Clone(m.Checks)
	seen := map[checkerKey]bool{}
	for _, evidence := range checks {
		key := checkerKey{Real: endpoint(evidence.GetReal().GetKey()), ID: string(evidence.GetCheckerId())}
		check, ok := m.Checks[key]
		if !ok || reals[key.Real] == nil || !proto.Equal(reals[key.Real].Real, evidence.GetReal()) ||
			evidence.GetVs().GetName() != m.VS || !bytes.Equal(evidence.GetVs().GetIncarnation(), incarnation) {
			return status.Error(codes.PermissionDenied, "checker outside current assignment")
		}
		started, completed := evidence.GetProbeStartedMs(), evidence.GetProbeCompletedMs()
		if seen[key] || started < m.Opened || completed > now || completed < started || completed-started > uint64(check.Timeout) ||
			started > math.MaxUint64-uint64(check.MaxAge) || started+uint64(check.MaxAge) <= now {
			return status.Error(codes.InvalidArgument, "duplicate checker or invalid probe interval")
		}
		if check.Probe != "" && (string(evidence.GetProbeId()) == check.Probe || started < check.Completed || completed <= check.Completed) {
			return status.Error(codes.Aborted, "probe does not advance checker history")
		}
		seen[key] = true
		if now >= check.Deadline {
			check.Eligible = false
		}
		switch {
		case evidence.Success == nil:
			check.Eligible = false
		case evidence.GetSuccess():
			check.Failures, check.Eligible = 0, true
		default:
			if check.Failures < 256 {
				check.Failures++
			}
			check.Eligible = check.Eligible && check.Failures <= check.Retries
		}
		check.Probe, check.Completed, check.Deadline = string(evidence.GetProbeId()), completed, started+uint64(check.MaxAge)
		if m.Sources[key.Real] == key.ID && evidence.QuorumWeight != nil {
			check.Weight, check.WeightUntil = evidence.GetQuorumWeight(), check.Deadline
		}
		m.Checks[key] = check
	}
	return nil
}

func (m *healthStream) Quorum(real endpointKey, activation []byte, now uint64) *pb.QuorumObservation {
	if m == nil || m.Sources[real] == "" {
		return nil
	}
	checker := m.Sources[real]
	observation := &pb.QuorumObservation{AssignmentId: []byte(m.ID), ConfigRevision: []byte(m.Revision), CheckerId: []byte(checker)}
	check := m.Checks[checkerKey{Real: real, ID: checker}]
	if !m.Gap && m.Sequence > 0 && len(activation) > 0 && bytes.Equal(activation, m.Activation) && now < m.Deadline && now < check.WeightUntil {
		observation.Weight, observation.DeadlineMs = &check.Weight, &check.WeightUntil
	}
	return observation
}

func (m *ModulePublisher) assignment(identity ResolvedIdentity, id []byte) (*healthStream, error) {
	if identity.Anonymous || identity.AuthMethod != AuthMethodX509 || identity.Username == "" {
		return nil, status.Error(codes.Unauthenticated, "verified account required")
	}
	if len(m.health) == 0 {
		return nil, status.Error(codes.Unavailable, "health authority unavailable")
	}
	for _, stream := range m.health {
		if stream.ID == string(id) && stream.Username == identity.Username {
			return stream, nil
		}
	}
	return nil, status.Error(codes.PermissionDenied, "health assignment not granted")
}

func (m *ModulePublisher) healthSnapshot(generation *zone.Generation, stream *healthStream, activation []byte) (*pb.SnapshotPage, []pb.AcceptedRealState, uint64, error) {
	view, record, err := m.virtualView(generation, stream.VS)
	if err != nil {
		return nil, nil, 0, err
	}
	states, valid := view.HealthStates(activation)
	if !valid {
		return nil, nil, 0, status.Error(codes.Aborted, "health activation changed")
	}
	domain, err := objectshm.ClockDomain()
	if err != nil || domain != stream.Domain {
		return nil, nil, 0, status.Error(codes.Unavailable, "unknown checker clock domain")
	}
	now, err := objectshm.MonotonicMillis()
	if err != nil || now > math.MaxUint64-uint64(stream.Lease) || now < stream.Opened {
		return nil, nil, 0, status.Error(codes.Unavailable, "invalid checker clock")
	}
	page := &pb.SnapshotPage{Accepted: m.version(record.Incarnation[:], record.MutationToken[:]), Chunk: unsafe.Slice(record.AcceptedExport.Get(), record.ExportSize)}
	return page, states, now, nil
}

// OpenHealthStream fences the old stream with a disabled publication.
func (m *ModulePublisher) OpenHealthStream(ctx context.Context, identity ResolvedIdentity, request *pb.OpenHealthStreamRequest) (*pb.OpenHealthStreamResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Release(1)
	stream, err := m.assignment(identity, request.GetAssignmentId())
	if err != nil {
		return nil, err
	}
	generation, err := m.pin(true)
	if err != nil {
		return nil, err
	}
	defer m.finishWrite(generation)
	page, _, now, err := m.healthSnapshot(generation, stream, request.GetActivationId())
	if err != nil {
		return nil, err
	}
	next := *stream
	next.Stream, next.Activation = newIdentity(), bytes.Clone(request.GetActivationId())
	next.Sequence, next.Opened, next.Deadline, next.Gap = 0, now, now+uint64(stream.Lease), false
	next.Receipts = map[uint64]observationReceipt{}
	next.Checks = maps.Clone(stream.Checks)
	for key, check := range next.Checks {
		next.Checks[key] = checkerState{Timeout: check.Timeout, Retries: check.Retries, MaxAge: check.MaxAge}
	}
	if _, err = m.publishHealth(ctx, generation, page, &next); err != nil {
		return nil, err
	}
	return &pb.OpenHealthStreamResponse{StreamId: bytes.Clone(next.Stream), ValidForMs: next.Lease}, nil
}

func (m *ModulePublisher) publishHealth(ctx context.Context, generation *zone.Generation, page *pb.SnapshotPage, next *healthStream) ([]byte, error) {
	if generation.Gen.Gen == math.MaxUint64 {
		return nil, status.Error(codes.ResourceExhausted, "generation exhausted")
	}
	_, err := m.publishRecord(ctx, generation, pb.Kind_KIND_VIRTUAL_SERVICE, next.VS, page.GetAccepted().GetIncarnation(), page.GetChunk(), nil, next, nil, nil)
	if err != nil {
		return nil, err
	}
	m.health[next.VS] = next
	return nextPublicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen), nil
}

type healthInput interface {
	proto.Message
	Validate() error
	GetContext() *pb.HealthContext
}

func (m *ModulePublisher) submitHealth(ctx context.Context, identity ResolvedIdentity, input healthInput) (*pb.HealthOutcome, error) {
	if err := m.validateRequest(input); err != nil {
		return nil, err
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Release(1)
	header := input.GetContext()
	stream, err := m.assignment(identity, header.GetAssignmentId())
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(header.GetStreamId(), stream.Stream) || !bytes.Equal(header.GetActivationId(), stream.Activation) || string(header.GetConfigRevision()) != stream.Revision {
		return nil, status.Error(codes.Aborted, "stale observation context")
	}
	_, query := input.(*pb.GetHealthOutcomeRequest)
	generation, err := m.pin(!query)
	if err != nil {
		return nil, err
	}
	if query {
		defer generation.Release()
	} else {
		defer m.finishWrite(generation)
	}
	page, states, now, err := m.healthSnapshot(generation, stream, header.GetActivationId())
	if err != nil {
		return nil, err
	}
	sequence := header.GetSeq()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(input)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	digest := sha256.Sum256(append([]byte(input.ProtoReflect().Descriptor().FullName()), body...))
	if receipt, ok := stream.Receipts[sequence]; ok {
		if !query && digest != receipt.Digest {
			return nil, status.Error(codes.Aborted, "conflicting observation sequence")
		}
		return proto.CloneOf(receipt.Outcome), nil
	}
	if query || sequence <= stream.Sequence {
		return nil, status.Error(codes.Unavailable, "outcome not retained")
	}
	if now >= stream.Deadline || stream.Gap {
		return nil, status.Error(codes.FailedPrecondition, "fresh observation stream required")
	}
	if sequence != stream.Sequence+1 {
		stream.Gap = true
		return nil, status.Error(codes.FailedPrecondition, "observation sequence gap")
	}
	view, initial := input.(*pb.SubmitHealthViewRequest)
	if initial != (stream.Sequence == 0) {
		return nil, status.Error(codes.FailedPrecondition, "stream must start with one complete view")
	}
	var checks []*pb.CheckerEvidence
	if initial {
		checks = view.GetChecks()
		if len(checks) != len(stream.Required) {
			return nil, status.Error(codes.InvalidArgument, "incomplete checker view")
		}
	} else if delta, ok := input.(*pb.SubmitHealthDeltaRequest); ok {
		checks = delta.GetChecks()
		if len(checks) == 0 {
			return nil, status.Error(codes.InvalidArgument, "empty checker delta")
		}
	}
	next := *stream
	if err := next.Observe(checks, page.GetAccepted().GetIncarnation(), states, now); err != nil {
		return nil, err
	}
	next.Sequence, next.Deadline = sequence, now+uint64(next.Lease)
	publication, err := m.publishHealth(ctx, generation, page, &next)
	if err != nil {
		return nil, err
	}
	outcome := &pb.HealthOutcome{AcceptedSequence: sequence, State: pb.OutcomeState_OUTCOME_STATE_PUBLISHED, TargetPublication: publication}
	if previous, ok := next.Receipts[sequence-1]; ok {
		outcome.PredecessorPublication = previous.Outcome.GetTargetPublication()
	}
	const retainedOutcomes = 256
	if sequence > retainedOutcomes {
		delete(next.Receipts, sequence-retainedOutcomes)
	}
	next.Receipts[sequence] = observationReceipt{Digest: digest, Outcome: outcome}
	return proto.CloneOf(outcome), nil
}

// SubmitHealthView requires every configured checker exactly once.
func (m *ModulePublisher) SubmitHealthView(ctx context.Context, identity ResolvedIdentity, request *pb.SubmitHealthViewRequest) (*pb.SubmitHealthViewResponse, error) {
	outcome, err := m.submitHealth(ctx, identity, request)
	if err != nil {
		return nil, err
	}
	return &pb.SubmitHealthViewResponse{Outcome: outcome}, nil
}

// SubmitHealthDelta applies the entire batch in one generation.
func (m *ModulePublisher) SubmitHealthDelta(ctx context.Context, identity ResolvedIdentity, request *pb.SubmitHealthDeltaRequest) (*pb.SubmitHealthDeltaResponse, error) {
	outcome, err := m.submitHealth(ctx, identity, request)
	if err != nil {
		return nil, err
	}
	return &pb.SubmitHealthDeltaResponse{Outcome: outcome}, nil
}

// HeartbeatHealth renews only the stream lease.
func (m *ModulePublisher) HeartbeatHealth(ctx context.Context, identity ResolvedIdentity, request *pb.HeartbeatHealthRequest) (*pb.HeartbeatHealthResponse, error) {
	outcome, err := m.submitHealth(ctx, identity, request)
	if err != nil {
		return nil, err
	}
	return &pb.HeartbeatHealthResponse{Outcome: outcome}, nil
}

// GetHealthOutcome returns the original publication without renewing any lease.
func (m *ModulePublisher) GetHealthOutcome(ctx context.Context, identity ResolvedIdentity, request *pb.GetHealthOutcomeRequest) (*pb.GetHealthOutcomeResponse, error) {
	outcome, err := m.submitHealth(ctx, identity, request)
	if err != nil {
		return nil, err
	}
	return &pb.GetHealthOutcomeResponse{Outcome: outcome}, nil
}

func (m *virtualView) HealthStates(activation []byte) ([]pb.AcceptedRealState, bool) {
	return m.states, len(m.activation) != 0 && hmac.Equal(activation, m.activation)
}
