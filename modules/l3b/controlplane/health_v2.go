package l3b

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"maps"
	"math"

	"golang.org/x/sync/semaphore"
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
	writer                     *semaphore.Weighted
	Required                   map[string]checkerState
	QuorumSource               string
	ID, VS, Revision, Domain   string
	Lease                      uint32
	Checks                     map[checkerKey]checkerState
	Activation, Stream         []byte
	Opened, Deadline, Sequence uint64
	Gap                        bool
	Receipts                   map[uint64]observationReceipt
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
			pb.ValidateObjectName(assignment.VS) != nil ||
			assignment.Revision == "" || len(assignment.Revision) > 256 || assignment.ClockDomain != domain || assignment.LeaseMs == 0 || len(assignment.Checks) == 0 {
			return nil, fmt.Errorf("invalid or duplicate L3B health assignment %q", assignment.ID)
		}
		seen[assignment.ID] = true
		stream := &healthStream{
			writer: semaphore.NewWeighted(1),
			ID:     assignment.ID, VS: assignment.VS, Revision: assignment.Revision,
			Domain: domain, Lease: assignment.LeaseMs,
			Required: map[string]checkerState{},
		}
		for _, check := range assignment.Checks {
			timeout := uint32(500)
			if check.AttemptTimeoutMs != nil {
				timeout = *check.AttemptTimeoutMs
			}
			if check.ID == "" || len(check.ID) > 256 || check.Retries == nil || timeout == 0 || check.MaxAgeMs == 0 || stream.Required[check.ID].MaxAge != 0 {
				return nil, fmt.Errorf("invalid or duplicate checker %q for %q", check.ID, assignment.VS)
			}
			if check.QuorumSource {
				if stream.QuorumSource != "" {
					return nil, fmt.Errorf("multiple quorum sources for %q", assignment.VS)
				}
				stream.QuorumSource = check.ID
			}
			stream.Required[check.ID] = checkerState{Timeout: timeout, MaxAge: check.MaxAgeMs, Retries: uint16(*check.Retries)}
		}
		streams[assignment.VS] = stream
	}
	return streams, nil
}

// Only the immediately preceding membership can retain its activation.
// Restoring a previous set must not revive its stream or probe history.
func (m *virtualView) ActivationFor(stream *healthStream, incarnation []byte, reals map[endpointKey]*pb.AcceptedRealState) []byte {
	if stream == nil || len(reals) == 0 {
		return nil
	}
	if m == nil || len(m.states) != len(reals) || !bytes.Equal(m.incarnation[:], incarnation) {
		return newIdentity()
	}
	for idx := range m.states {
		real := m.states[idx].Real
		current := reals[endpoint(real.Key)]
		if current == nil || !bytes.Equal(current.Real.Incarnation, real.Incarnation) {
			return newIdentity()
		}
	}
	return m.activation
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
		if reals[key.Real] == nil || !proto.Equal(reals[key.Real].Real, evidence.GetReal()) ||
			evidence.GetVs().GetName() != m.VS || !bytes.Equal(evidence.GetVs().GetIncarnation(), incarnation) {
			return status.Error(codes.PermissionDenied, "checker outside current assignment")
		}
		check, ok := m.Checks[key]
		if !ok {
			check, ok = m.Required[key.ID]
			if !ok {
				return status.Error(codes.PermissionDenied, "checker outside current assignment")
			}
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
		if m.QuorumSource == key.ID && evidence.QuorumWeight != nil {
			check.Weight, check.WeightUntil = evidence.GetQuorumWeight(), check.Deadline
		}
		m.Checks[key] = check
	}
	return nil
}

func (m *healthStream) Quorum(real endpointKey, activation []byte, now uint64) *pb.QuorumObservation {
	if m == nil || m.QuorumSource == "" {
		return nil
	}
	checker := m.QuorumSource
	observation := &pb.QuorumObservation{AssignmentId: []byte(m.ID), ConfigRevision: []byte(m.Revision), CheckerId: []byte(checker)}
	check := m.Checks[checkerKey{Real: real, ID: checker}]
	if !m.Gap && m.Sequence > 0 && len(activation) > 0 && bytes.Equal(activation, m.Activation) && now < m.Deadline && now < check.WeightUntil {
		observation.Weight, observation.DeadlineMs = &check.Weight, &check.WeightUntil
	}
	return observation
}

func (m *ModulePublisher) assignment(id []byte) (*healthStream, error) {
	if len(m.health) == 0 {
		return nil, status.Error(codes.Unavailable, "health authority unavailable")
	}
	for _, stream := range m.health {
		if stream.ID == string(id) {
			return stream, nil
		}
	}
	return nil, status.Error(codes.PermissionDenied, "unknown health assignment")
}

// Stream replacements share the assignment's writer.
func (m *healthStream) AcquireWriter(ctx context.Context) error {
	return m.writer.Acquire(ctx, 1)
}

func (m *healthStream) ReleaseWriter() { m.writer.Release(1) }

func (m *healthStream) SameWriter(other *healthStream) bool { return m.writer == other.writer }

// Receipt lookups take only state and see the last committed sequence.
func (m *ModulePublisher) admitHealth(ctx context.Context, id []byte, query bool) (*healthStream, error) {
	var stream *healthStream
	var lookupErr error
	err := m.admit(ctx, func(wait context.Context) error {
		if err := m.state.Acquire(wait, 1); err != nil {
			return err
		}
		stream, lookupErr = m.assignment(id)
		if lookupErr != nil {
			m.state.Release(1)
			return nil
		}
		if query {
			return nil
		}
		m.state.Release(1)
		if err := stream.AcquireWriter(wait); err != nil {
			return err
		}
		if err := m.state.Acquire(wait, 1); err != nil {
			stream.ReleaseWriter()
			return err
		}
		stream = m.health[stream.VS]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return stream, lookupErr
}

func dataplaneClockDomain() (string, error) {
	domain, err := objectshm.ClockDomain()
	if err != nil {
		return "", status.Error(codes.Unavailable, "unknown dataplane clock domain")
	}
	return domain, nil
}

func (m *ModulePublisher) healthSnapshot(generation *zone.Generation, stream *healthStream, activation []byte, domain string) (*pb.SnapshotPage, []pb.AcceptedRealState, uint64, error) {
	view, record, err := m.virtualView(generation, stream.VS)
	if err != nil {
		return nil, nil, 0, err
	}
	states, valid := view.HealthStates(activation)
	if !valid {
		return nil, nil, 0, status.Error(codes.Aborted, "health activation changed")
	}
	if domain != stream.Domain {
		return nil, nil, 0, status.Error(codes.Unavailable, "unknown checker clock domain")
	}
	now, err := objectshm.MonotonicMillis()
	if err != nil || now > math.MaxUint64-uint64(stream.Lease) || now < stream.Opened {
		return nil, nil, 0, status.Error(codes.Unavailable, "invalid checker clock")
	}
	body := view.Export
	page := &pb.SnapshotPage{Accepted: m.version(record.Incarnation[:], record.MutationToken[:]), Chunk: body}
	return page, states, now, nil
}

// OpenHealthStream fences the old stream with a disabled publication.
func (m *ModulePublisher) OpenHealthStream(ctx context.Context, request *pb.OpenHealthStreamRequest) (*pb.OpenHealthStreamResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	domain, err := dataplaneClockDomain()
	if err != nil {
		return nil, err
	}
	stream, err := m.admitHealth(ctx, request.GetAssignmentId(), false)
	if err != nil {
		return nil, err
	}
	defer stream.ReleaseWriter()
	next := *stream
	m.state.Release(1)
	next.Stream, next.Activation = newIdentity(), bytes.Clone(request.GetActivationId())
	next.Sequence, next.Gap = 0, false
	next.Receipts = map[uint64]observationReceipt{}
	next.Checks = map[checkerKey]checkerState{}
	if err := m.lock(ctx); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer m.release()
	if m.health[stream.VS] != stream {
		return nil, status.Error(codes.Aborted, "observation stream changed")
	}
	_, err = m.publishHealth(ctx, domain, &next, nil)
	if err != nil {
		return nil, err
	}
	return &pb.OpenHealthStreamResponse{StreamId: bytes.Clone(next.Stream), ValidForMs: next.Lease}, nil
}

func (m *ModulePublisher) publishHealth(ctx context.Context, domain string, next *healthStream, checks []*pb.CheckerEvidence) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	generation, err := m.pin(ctx, true)
	if err != nil {
		return nil, err
	}
	defer m.finishWrite(ctx, generation)
	page, states, now, err := m.healthSnapshot(generation, next, next.Activation, domain)
	if err != nil {
		return nil, err
	}
	if next.Sequence == 0 {
		next.Opened = now
	} else if now >= next.Deadline {
		return nil, status.Error(codes.FailedPrecondition, "fresh observation stream required")
	} else if err := next.Observe(checks, page.GetAccepted().GetIncarnation(), states, now); err != nil {
		return nil, err
	}
	next.Deadline = now + uint64(next.Lease)
	publication := nextPublicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen)
	if publication == nil {
		return nil, status.Error(codes.ResourceExhausted, "generation exhausted")
	}
	_, err = m.publishVirtual(ctx, generation, next.VS, page.GetAccepted().GetIncarnation(), page.GetChunk(), virtualUpdate{Observation: next, Domain: domain})
	if err != nil {
		return nil, err
	}
	m.health[next.VS] = next
	return publication, nil
}

type healthInput interface {
	proto.Message
	Validate() error
	GetContext() *pb.HealthContext
}

func (m *ModulePublisher) submitHealth(ctx context.Context, input healthInput) (*pb.HealthOutcome, error) {
	if err := m.validateRequest(input); err != nil {
		return nil, err
	}
	header := input.GetContext()
	_, query := input.(*pb.GetHealthOutcomeRequest)
	var digest [32]byte
	if !query {
		body, err := proto.MarshalOptions{Deterministic: true}.Marshal(input)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		digest = sha256.Sum256(append([]byte(input.ProtoReflect().Descriptor().FullName()), body...))
	}
	domain, err := dataplaneClockDomain()
	if err != nil {
		return nil, err
	}
	stream, err := m.admitHealth(ctx, header.GetAssignmentId(), query)
	if err != nil {
		return nil, err
	}
	if !query {
		defer stream.ReleaseWriter()
	}
	stateHeld := true
	defer func() {
		if stateHeld {
			m.state.Release(1)
		}
	}()
	if !bytes.Equal(header.GetStreamId(), stream.Stream) || !bytes.Equal(header.GetActivationId(), stream.Activation) || string(header.GetConfigRevision()) != stream.Revision {
		return nil, status.Error(codes.Aborted, "stale observation context")
	}
	generation, err := m.pinPublished(ctx, false)
	if err != nil {
		return nil, err
	}
	_, states, now, err := m.healthSnapshot(generation, stream, header.GetActivationId(), domain)
	generation.ReleaseContext(ctx)
	if err != nil {
		return nil, err
	}
	sequence := header.GetSeq()
	if receipt, ok := stream.Receipts[sequence]; ok {
		if !query && digest != receipt.Digest {
			return nil, status.Error(codes.Aborted, "conflicting observation sequence")
		}
		return proto.CloneOf(receipt.Outcome), nil
	}
	if query || sequence <= stream.Sequence {
		if !query {
			// A replay beyond retained history requires a new complete view.
			stream.Gap = true
		}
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
		if len(checks) != len(states)*len(stream.Required) {
			return nil, status.Error(codes.InvalidArgument, "incomplete checker view")
		}
	} else if delta, ok := input.(*pb.SubmitHealthDeltaRequest); ok {
		checks = delta.GetChecks()
		if len(checks) == 0 {
			return nil, status.Error(codes.InvalidArgument, "empty checker delta")
		}
	}
	// Waiting for the writer must not make a future probe valid.
	for _, check := range checks {
		if check.GetProbeCompletedMs() > now {
			return nil, status.Error(codes.InvalidArgument, "probe completed after admission")
		}
	}
	next := *stream
	next.Sequence = sequence
	// Wait for the previous switch without blocking receipt and status reads.
	stateHeld = false
	m.state.Release(1)
	if err := m.lock(ctx); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer m.release()
	if m.health[stream.VS] != stream || stream.Gap || !stream.SameWriter(&next) {
		return nil, status.Error(codes.Aborted, "observation stream changed")
	}
	publication, err := m.publishHealth(ctx, domain, &next, checks)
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
func (m *ModulePublisher) SubmitHealthView(ctx context.Context, request *pb.SubmitHealthViewRequest) (*pb.SubmitHealthViewResponse, error) {
	outcome, err := m.submitHealth(ctx, request)
	if err != nil {
		return nil, err
	}
	return &pb.SubmitHealthViewResponse{Outcome: outcome}, nil
}

// SubmitHealthDelta applies the entire batch in one generation.
func (m *ModulePublisher) SubmitHealthDelta(ctx context.Context, request *pb.SubmitHealthDeltaRequest) (*pb.SubmitHealthDeltaResponse, error) {
	outcome, err := m.submitHealth(ctx, request)
	if err != nil {
		return nil, err
	}
	return &pb.SubmitHealthDeltaResponse{Outcome: outcome}, nil
}

// HeartbeatHealth renews only the stream lease.
func (m *ModulePublisher) HeartbeatHealth(ctx context.Context, request *pb.HeartbeatHealthRequest) (*pb.HeartbeatHealthResponse, error) {
	outcome, err := m.submitHealth(ctx, request)
	if err != nil {
		return nil, err
	}
	return &pb.HeartbeatHealthResponse{Outcome: outcome}, nil
}

// GetHealthOutcome returns the original publication without renewing any lease.
func (m *ModulePublisher) GetHealthOutcome(ctx context.Context, request *pb.GetHealthOutcomeRequest) (*pb.GetHealthOutcomeResponse, error) {
	outcome, err := m.submitHealth(ctx, request)
	if err != nil {
		return nil, err
	}
	return &pb.GetHealthOutcomeResponse{Outcome: outcome}, nil
}

func (m *virtualView) HealthStates(activation []byte) ([]pb.AcceptedRealState, bool) {
	return m.states, len(m.activation) != 0 && hmac.Equal(activation, m.activation)
}
