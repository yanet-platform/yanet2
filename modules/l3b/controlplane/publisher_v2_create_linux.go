package l3b

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"

	"google.golang.org/protobuf/proto"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// The request kinds the operation manifest carries for the two creates. The numbers
// are owned by the authority package, which checks them, so the producer cannot
// drift from the check.
const (
	PublisherV2RequestKindCreateService        = authority.PublisherV2RequestKindCreateService
	PublisherV2RequestKindCreateVirtualService = authority.PublisherV2RequestKindCreateVirtualService
)

// ErrPublisherV2AlreadyExists answers a create whose name is already accepted.
var ErrPublisherV2AlreadyExists = errors.New(
	"publisher_v2: the name is already accepted",
)

// ErrPublisherV2PermitRefused answers a create whose permit does not name a live
// grant for this name, kind and instance.
var ErrPublisherV2PermitRefused = errors.New(
	"publisher_v2: the create permit is not a live grant for this create",
)

// permitPair is the exact name and kind an absence interval belongs to.
type permitPair struct {
	Name string
	Kind authority.PermitKind
}

// permitObservation is the absence this publisher proved when it issued a grant.
//
// The interval is the pair's own, not a wall-clock instant and not the whole
// catalogue's: a pair keeps its interval until its own accepted transition, and a
// create must carry the current interval of its pair, so an observation of an
// earlier interval is refused. The shared grant is also bound to the predecessor
// root it was issued against, so an acceptance of another name does not touch it.
type permitObservation struct {
	Name         string
	Kind         authority.PermitKind
	Generation   uint64
	RootIdentity uint64
	AbsenceStart uint64
	AbsenceEnd   uint64
	Expires      uint64
}

// pairInterval returns the interval the pair is in now.
func (m *PublisherV2Authority) pairInterval(pair permitPair) uint64 {
	return m.intervals[pair]
}

// rememberPermit records one issued grant and drops the observations that have
// expired, so the map is bounded by the grant lifetime.
//
// Expiry is the one wall-clock value in the observation: the interval belongs to
// the pair and is never compared with a clock.
func (m *PublisherV2Authority) rememberPermit(
	token []byte, observation permitObservation, now uint64,
) {
	if m.observations == nil {
		m.observations = map[string]permitObservation{}
	}
	for key, stored := range m.observations {
		if stored.Expires <= now {
			delete(m.observations, key)
		}
	}
	m.observations[string(token)] = observation
}

// advancePairInterval records the accepted transition of one pair in this
// publisher's own map.
//
// It is not the sealed effect: that is the acceptance itself, which publishes the
// candidate naming this object. This map is only what this publisher observed, so it
// is updated after the acceptance, and it cannot turn an accepted create into an
// error.
//
// It runs only after the acceptance answered success, so the outcome it records is
// the proven one: the pair's interval moves, and every observation of that pair
// stops naming a current interval. Nothing here can turn an accepted create into an
// error, and no other pair is touched.
func (m *PublisherV2Authority) advancePairInterval(pair permitPair) {
	if m.intervals == nil {
		m.intervals = map[permitPair]uint64{}
	}
	m.intervals[pair] = m.intervals[pair] + 1
	for key, stored := range m.observations {
		if stored.Name == pair.Name && stored.Kind == pair.Kind {
			delete(m.observations, key)
		}
	}
}

// takePermit validates a token's absence observation without consuming it.
//
// A token this publisher did not issue has no observation, and a create cannot be
// accepted against one: the grant alone does not say which absence it reserves. An
// observation of an interval the pair has already left is stale rather than valid.
func (m *PublisherV2Authority) takePermit(
	token []byte, name string, kind authority.PermitKind,
) (permitObservation, bool) {
	observation, ok := m.observations[string(token)]
	if !ok || observation.Name != name || observation.Kind != kind ||
		observation.Generation != m.pairInterval(permitPair{name, kind}) {
		return permitObservation{}, false
	}

	return observation, true
}

// PrepareCreate issues the permit a create of one absent name needs.
//
// The absence interval is the instant this publisher observed the name absent: it
// is the observation the grant is bound to, and accepting a create fences every
// grant of an earlier interval. Nothing is written but the grant itself.
func (m *PublisherV2Authority) PrepareCreate(
	request *l3bpb.PrepareCreateRequest,
) ([]byte, uint32, error) {
	if m == nil {
		return nil, 0, errPublisherV2Detached
	}
	m.mutation.Lock()
	defer m.mutation.Unlock()
	if m.backend == nil || m.participant == nil {
		return nil, 0, errPublisherV2Detached
	}
	epoch := m.backend.Epoch()
	if epoch == 0 {
		return nil, 0, errors.New("publisher_v2 authority has no epoch")
	}
	var kind authority.PermitKind
	switch request.GetKind() {
	case l3bpb.Kind_KIND_SERVICE:
		kind = authority.PermitKindService
	case l3bpb.Kind_KIND_VIRTUAL_SERVICE:
		kind = authority.PermitKindVirtualService
	case l3bpb.Kind_KIND_MODULE_CONFIG:
		kind = authority.PermitKindModuleConfig
	default:
		return nil, 0, errors.New("unsupported permit kind")
	}
	name := request.GetName()
	if err := checkCatalogueName(name); err != nil {
		return nil, 0, err
	}
	// The permit exists to reserve a name that is absent now; a name the accepted
	// snapshot already holds is not the one this call may issue for.
	root, err := m.participant.ResolveAcceptedSnapshotRoot(epoch)
	if err != nil {
		return nil, 0, err
	}
	section := root.Services
	switch kind {
	case authority.PermitKindVirtualService:
		section = root.VirtualServices
	case authority.PermitKindModuleConfig:
		section = root.ModuleConfigs
	}
	if _, exists := findSnapshotRow(section, name); exists {
		return nil, 0, ErrPublisherV2AlreadyExists
	}
	now, err := authority.MonotonicMilliseconds()
	if err != nil {
		return nil, 0, err
	}
	entropy := make([]byte, authority.PermitEntropyBytes)
	if _, err := rand.Read(entropy); err != nil {
		return nil, 0, fmt.Errorf("read permit entropy: %w", err)
	}
	// The interval belongs to this name and kind: it starts at the pair's current
	// generation and ends with its next accepted transition. A create has to carry
	// that current interval, so an observation of an earlier interval of the same pair
	// is refused, and another name's grants are not involved at all.
	pair := permitPair{Name: name, Kind: kind}
	generation := m.pairInterval(pair)
	if generation == ^uint64(0) {
		return nil, 0, errors.New("the pair's interval cannot advance")
	}
	absenceStart := generation
	absenceEnd := generation + 1
	token, err := m.participant.IssuePermit(
		epoch, m.instance, kind, name, absenceStart, absenceEnd, now, entropy,
	)
	if err != nil {
		return nil, 0, err
	}
	m.rememberPermit(token, permitObservation{
		Name:         name,
		Kind:         kind,
		Generation:   generation,
		RootIdentity: root.Ref.Identity,
		AbsenceStart: absenceStart,
		AbsenceEnd:   absenceEnd,
		Expires:      now + authority.PermitLifetimeMilliseconds,
	}, now)

	return token, uint32(authority.PermitLifetimeMilliseconds), nil
}

// CreateService creates one service under its permit.
//
// The whole reservation is proved before the first shared change: the name is
// absent from the accepted snapshot, the F30 service export is built by the one
// codec that owns that format, the record's exact length is computed from that
// export, and the plan proves the room, the cell and the chain before any cell is
// published. The permit is checked without consuming it, the record and the
// candidate are sealed, the manifest and the receipts follow, D1 is adopted, and
// the acceptance publishes the new root; a later grant of the same name is refused
// because the name is then in the accepted snapshot and because a grant is bound to
// the predecessor it was observed against.
func (m *PublisherV2Authority) CreateService(
	request *l3bpb.CreateServiceRequest,
) (authority.MutationToken, error) {
	var accepted authority.MutationToken
	if m == nil {
		return accepted, errPublisherV2Detached
	}
	m.mutation.Lock()
	defer m.mutation.Unlock()
	if m.backend == nil || m.participant == nil {
		return accepted, errPublisherV2Detached
	}
	epoch := m.backend.Epoch()
	if epoch == 0 {
		return accepted, errors.New("publisher_v2 authority has no epoch")
	}
	name := request.GetName()
	if err := checkCatalogueName(name); err != nil {
		return accepted, err
	}
	binding := request.GetPolicy()
	if binding == nil {
		return accepted, errors.New("a service create carries no policy")
	}
	if err := binding.Validate(); err != nil {
		return accepted, fmt.Errorf("invalid policy: %w", err)
	}
	permit := request.GetPermit()
	if len(permit) != authority.PermitTokenBytes {
		return accepted, fmt.Errorf(
			"permit must be exactly %d bytes, got %d",
			authority.PermitTokenBytes, len(permit),
		)
	}
	// The export is the accepted form of this service, built by the codec that
	// owns it, so the record and every later read describe the same bytes.
	export, err := l3bpb.EncodeServiceExport(name, binding)
	if err != nil {
		return accepted, err
	}
	// The policy the record will name is the one this exact export carries: the body
	// is decoded back and its binding is what the frame is built from, so a frame is
	// never derived from the request while the export says something else.
	exportedName, exportedPolicy, err := l3bpb.DecodeServiceExport(export)
	if err != nil {
		return accepted, err
	}
	if exportedName != name {
		return accepted, errors.New("the service export names another service")
	}
	frame, err := canonicalPolicyFrame(exportedPolicy)
	if err != nil {
		return accepted, err
	}
	requestFrame, err := canonicalPolicyFrame(binding)
	if err != nil {
		return accepted, err
	}
	if !bytes.Equal(frame, requestFrame) {
		return accepted, errors.New(
			"the policy frame of the export is not the frame of the request",
		)
	}
	recordBytes, ok := authority.ServiceRecordSize(uint64(len(export)))
	if !ok {
		return accepted, errors.New("the service export has no exact record size")
	}
	normalized, err := canonicalRequestBytes(request)
	if err != nil {
		return accepted, err
	}

	root, err := m.participant.ResolveAcceptedSnapshotRoot(epoch)
	if err != nil {
		return accepted, err
	}
	if _, exists := findSnapshotRow(root.Services, name); exists {
		return accepted, ErrPublisherV2AlreadyExists
	}
	// The pair this record names is built by this create itself: the compiled
	// policy is the canonical frame of the exact F30 the record publishes, and the
	// counter catalogue is bound to that policy and to the roster the launch proved.
	// A pair of references from outside the operation is not this create's pair, so
	// none is accepted.
	if !authority.IsEmptyPolicyFrame(frame) {
		return accepted, authority.ErrPolicyFrameNotEmpty
	}
	policyBytes, ok := authority.ServicePolicyRecordSize(len(frame))
	if !ok {
		return accepted, errors.New("the policy frame has no exact record size")
	}
	// Admission is proved first and spends nothing: a create that cannot be
	// admitted must not move the journal, the identities or the plan.
	observation, ok := m.takePermit(permit, name, authority.PermitKindService)
	if !ok {
		return accepted, ErrPublisherV2PermitRefused
	}
	now, err := authority.MonotonicMilliseconds()
	if err != nil {
		return accepted, err
	}
	if err := m.participant.CheckPermit(
		epoch, m.instance, authority.PermitKindService, name, permit,
		observation.AbsenceStart, observation.AbsenceEnd, now,
	); err != nil {
		return accepted, ErrPublisherV2PermitRefused
	}
	index, err := m.participant.JournalNextIndex(epoch)
	if err != nil {
		return accepted, err
	}
	operation := index + 1
	// The roster is the one the launch composed for its dataplane participant: its
	// worker and journal pairs are what the catalogue names, and a roster that does
	// not prove them refuses the create here — before PlanObjectAppends, so before
	// the first intent is opened and before any identity is spent.
	roster, err := m.participant.RosterSnapshot(epoch)
	if err != nil {
		return accepted, authority.ErrRosterUnproven
	}
	countersBytes, ok := authority.PolicyCountersRecordSize(len(roster.Rows))
	if !ok {
		return accepted, authority.ErrRosterUnproven
	}
	plan := []authority.ObjectAppend{
		{
			Reference: 0,
			Block:     authority.ServicePolicyBlock,
			Bytes:     policyBytes,
			TailBytes: uint64(len(frame)),
		},
		{
			Reference: 1,
			Block:     authority.PolicyCountersBlock,
			Bytes:     countersBytes,
			Rows:      uint64(len(roster.Rows)),
		},
		{
			Reference: 2,
			Block:     authority.ServiceBlock,
			Bytes:     recordBytes,
			TailBytes: uint64(len(export)),
		},
	}
	// The whole reservation is proved under one lock before anything is spent: the
	// candidate's room in its own arena, the exact length, the room, the cell and the
	// chain of every object record, and the identity budget this operation needs.
	// The budget is the object incarnation, the service record, the compiled policy,
	// the counter catalogue, the candidate and the manifest, D1 and D2 cells: eight
	// identities. The journal slot costs none, because its identity is its own
	// sequence number.
	planRanges, snapshotRange, err := m.participant.PlanObjectAppends(
		epoch, index, operation, root.Ref, 0,
		authority.AcceptedSnapshotBlockA,
		len(root.Services)+1, len(root.VirtualServices), len(root.ModuleConfigs),
		8, plan,
	)
	if err != nil {
		return accepted, err
	}
	// The incarnation is this object's stable identity; it is spent only after the
	// reservation exists.
	incarnation, err := m.participant.ReserveObjectIdentity()
	if err != nil {
		return accepted, err
	}
	policyRef, err := m.participant.AppendServicePolicy(
		epoch, index, operation, 0, incarnation, frame, planRanges[0],
	)
	if err != nil {
		return accepted, err
	}
	countersRef, err := m.participant.AppendPolicyCounters(
		epoch, index, operation, 1, incarnation, policyRef, roster,
		planRanges[1],
	)
	if err != nil {
		return accepted, err
	}
	recordRef, err := m.participant.AppendServiceRecord(
		epoch, index, operation, 2, authority.ServiceRecord{
			Incarnation:    incarnation,
			Name:           name,
			CompiledPolicy: policyRef,
			PolicyCounters: countersRef,
			Export:         export,
		},
		planRanges[2],
	)
	if err != nil {
		return accepted, err
	}
	// A create adds one member to the service list: the new row carries the member
	// revision a create starts from, and every other row and revision stays.
	composition, err := authority.AdvanceAcceptedSnapshot(
		authority.AcceptedSnapshot{
			Predecessor:            root.Ref,
			Services:               root.Services,
			VirtualServices:        root.VirtualServices,
			ModuleConfigs:          root.ModuleConfigs,
			ServiceRevision:        root.ServiceRevision,
			VirtualServiceRevision: root.VirtualServiceRevision,
			ModuleConfigRevision:   root.ModuleConfigRevision,
		},
		authority.SnapshotChange{Services: 1},
	)
	if err != nil {
		return accepted, err
	}
	composition.Services = append(composition.Services, authority.SnapshotRow{
		Name:           name,
		Record:         recordRef,
		MemberRevision: authority.InitialSnapshotRevision,
	})
	sort.Slice(composition.Services, func(first, second int) bool {
		return composition.Services[first].Name < composition.Services[second].Name
	})
	// The candidate lives in a snapshot arena, not in one of the three object
	// arenas, but its range was reserved by the same plan as the object records, so
	// the seal writes where the plan proved room for exactly these bytes.
	candidate, err := m.participant.SealAcceptedSnapshot(
		epoch, operation, composition, authority.AcceptedSnapshotBlockA,
		snapshotRange,
	)
	if err != nil {
		return accepted, err
	}
	reserved := []authority.AllocationRef{recordRef, policyRef, countersRef}
	requestKind := PublisherV2RequestKindCreateService
	if err := m.participant.JournalAppendAt(epoch, index, authority.JournalRequest{
		Operation:   operation,
		Publisher:   m.incarnation,
		Epoch:       epoch,
		RequestKind: requestKind,
		Target:      recordRef.Identity,
		Predecessor: root.Ref,
		Candidate:   candidate,
		Reserved:    reserved,
	}); err != nil {
		return accepted, err
	}
	cell, err := m.participant.ClaimManifestCell(epoch, index, operation)
	if err != nil {
		return accepted, err
	}
	d1, err := m.participant.ClaimReceiptCell(epoch, index, operation, authority.ReceiptD1)
	if err != nil {
		return accepted, err
	}
	d2, err := m.participant.ClaimReceiptCell(epoch, index, operation, authority.ReceiptD2)
	if err != nil {
		return accepted, err
	}
	cohort, err := m.participant.WorkingCohort(epoch)
	if err != nil {
		return accepted, err
	}
	manifest := authority.OperationManifest{
		Operation:     operation,
		Epoch:         epoch,
		Publisher:     m.incarnation,
		RequestKind:   requestKind,
		Target:        recordRef.Identity,
		Predecessor:   root.Ref,
		Candidate:     candidate,
		Cohort:        cohort,
		RequestDigest: authority.RequestDigest(normalized),
		Reserved:      reserved,
	}
	payload, err := authority.EncodeOperationManifest(manifest)
	if err != nil {
		return accepted, err
	}
	if err := m.participant.SealOperationManifest(
		epoch, index, operation, cell, manifest,
	); err != nil {
		return accepted, err
	}
	if err := m.participant.SealD1Receipt(
		epoch, index, operation, d1, cohort, candidate,
		authority.OperationManifestDigest(payload),
		uint32(len(reserved)), uint32(recordBytes),
	); err != nil {
		return accepted, err
	}
	if err := m.participant.JournalAdoptD1(epoch, index, operation,
		authority.D1Adoption{Receipt: d1, Cohort: cohort, Index: index},
	); err != nil {
		return accepted, err
	}

	accepted = authority.MutationToken{Epoch: epoch, Identity: recordRef.Identity}
	if err := m.participant.SealD2Receipt(
		epoch, index, operation, d2, accepted,
	); err != nil {
		return authority.MutationToken{}, err
	}
	// The grant is checked inside the acceptance itself: the same protection that
	// resolves the manifest, compares the cohort and runs the CAS decides the expiry,
	// and it reads the clock there, so the deciding instant is the instant of the CAS
	// and not the start of the operation. A refusal leaves the grant as it was, valid
	// until its own expiry, and the sealed effect stays an unaccepted reservation the
	// journal recovers.
	admission := authority.PermitAdmission{
		Instance:     m.instance,
		Kind:         uint64(authority.PermitKindService),
		Name:         name,
		Token:        permit,
		AbsenceStart: observation.AbsenceStart,
		AbsenceEnd:   observation.AbsenceEnd,
	}
	// The acceptance proves the admission from the request bytes itself, with its
	// own decoder chosen by the sealed request kind.
	if err := m.participant.JournalAcceptMutation(
		epoch, index, operation, normalized, accepted, &admission,
	); err != nil {
		return authority.MutationToken{}, err
	}
	// The proven acceptance is what makes the earlier interval of this pair stale: the
	// catalogue moved for this name, so every grant issued against the previous
	// interval of the same name and kind is stale, and nothing else is.
	m.advancePairInterval(permitPair{Name: name, Kind: authority.PermitKindService})

	return accepted, nil
}

// CreateModuleConfig creates one module configuration under its permit.
//
// The whole reservation is proved before the first shared change of the
// journal: the request envelope is validated whole, the name is absent, the
// one link names the exact accepted virtual service and its incarnation, and
// the candidate's revision is advanced before the stage spends its extent.
// The staged role-5 record carries the export of the request's own
// configuration. The permit is checked without consuming
// it, the stage returns the record and the candidate's reservation from one
// planner run, the candidate is sealed from that plan, and the manifest, D1 and
// D2 follow the existing create sequence before the single acceptance CAS.
// The accepted incarnation is read back from the sealed role-5 record itself.
func (m *PublisherV2Authority) CreateModuleConfig(
	request *l3bpb.CreateModuleConfigRequest,
) (l3bpb.AcceptedVersion, error) {
	var accepted l3bpb.AcceptedVersion
	if m == nil {
		return accepted, errPublisherV2Detached
	}
	m.mutation.Lock()
	defer m.mutation.Unlock()
	if m.backend == nil || m.participant == nil {
		return accepted, errPublisherV2Detached
	}
	epoch := m.backend.Epoch()
	if epoch == 0 {
		return accepted, errors.New("publisher_v2 authority has no epoch")
	}
	// The whole request envelope is validated before anything is observed:
	// the direct create runs the same validator the routed create runs, so
	// unknown outer fields cannot reach the digest and the sealed effect.
	if err := request.Validate(); err != nil {
		return accepted, fmt.Errorf("invalid module config create: %w", err)
	}
	config := request.GetConfig()
	name := config.GetName()
	if err := checkCatalogueName(name); err != nil {
		return accepted, err
	}
	// The local profile holds exactly one binding whose incarnation is one
	// eight-byte nonzero identity, so a create of another shape is refused
	// before anything is observed.
	members := config.GetBindings().GetMembers()
	if len(members) != 1 {
		return accepted, errors.New("the module config create carries one binding")
	}
	member := members[0]
	if err := checkCatalogueName(member.GetName()); err != nil {
		return accepted, err
	}
	if len(member.GetIncarnation()) != 8 ||
		binary.BigEndian.Uint64(member.GetIncarnation()) == 0 {
		return accepted, errors.New(
			"a module config binding names no virtual service incarnation",
		)
	}
	permit := request.GetPermit()
	if len(permit) != authority.PermitTokenBytes {
		return accepted, fmt.Errorf(
			"permit must be exactly %d bytes, got %d",
			authority.PermitTokenBytes, len(permit),
		)
	}
	normalized, err := canonicalRequestBytes(request)
	if err != nil {
		return accepted, err
	}

	root, err := m.participant.ResolveAcceptedSnapshotRoot(epoch)
	if err != nil {
		return accepted, err
	}
	if _, exists := findSnapshotRow(root.ModuleConfigs, name); exists {
		return accepted, ErrPublisherV2AlreadyExists
	}
	// The linked virtual service is the row the accepted snapshot holds and the
	// object the request named: the row gives the exact reference, and the
	// sealed record gives the stable incarnation the request carries.
	memberRow, ok := findSnapshotRow(root.VirtualServices, member.GetName())
	if !ok {
		return accepted, fmt.Errorf(
			"virtual service %q is not in the accepted snapshot", member.GetName(),
		)
	}
	memberRecord, err := m.participant.ResolveVirtualServiceRecord(memberRow.Record)
	if err != nil {
		return accepted, err
	}
	if memberRecord.Incarnation != binary.BigEndian.Uint64(member.GetIncarnation()) {
		return accepted, errors.New(
			"virtual service is not at the incarnation the request named",
		)
	}
	// Admission is proved first and spends nothing: a create that cannot be
	// admitted must not move the journal, the identities or the stage.
	observation, ok := m.takePermit(permit, name, authority.PermitKindModuleConfig)
	if !ok {
		return accepted, ErrPublisherV2PermitRefused
	}
	now, err := authority.MonotonicMilliseconds()
	if err != nil {
		return accepted, err
	}
	if err := m.participant.CheckPermit(
		epoch, m.instance, authority.PermitKindModuleConfig, name, permit,
		observation.AbsenceStart, observation.AbsenceEnd, now,
	); err != nil {
		return accepted, ErrPublisherV2PermitRefused
	}
	// The candidate's revision is computed before the stage spends anything:
	// a predecessor whose module-config revision cannot advance is a
	// deterministic no-write refusal, not a spent extent the journal has to
	// retain. Only the module-config revision advances: the composition
	// copies every other row and revision the predecessor holds.
	composition, err := authority.AdvanceAcceptedSnapshot(
		authority.AcceptedSnapshot{
			Predecessor:            root.Ref,
			Services:               root.Services,
			VirtualServices:        root.VirtualServices,
			ModuleConfigs:          root.ModuleConfigs,
			ServiceRevision:        root.ServiceRevision,
			VirtualServiceRevision: root.VirtualServiceRevision,
			ModuleConfigRevision:   root.ModuleConfigRevision,
		},
		authority.SnapshotChange{ModuleConfigs: 1},
	)
	if err != nil {
		return accepted, err
	}
	index, err := m.participant.JournalNextIndex(epoch)
	if err != nil {
		return accepted, err
	}
	operation := index + 1
	staged, err := m.participant.StageModuleConfig(
		epoch, index, root.Ref, memberRow.Record, config,
	)
	if err != nil {
		return accepted, err
	}
	// The new row starts at the member revision zero a non-service list
	// carries.
	composition.ModuleConfigs = append(composition.ModuleConfigs,
		authority.SnapshotRow{Name: name, Record: staged.Record},
	)
	sort.Slice(composition.ModuleConfigs, func(first, second int) bool {
		return composition.ModuleConfigs[first].Name <
			composition.ModuleConfigs[second].Name
	})
	// The candidate is sealed into the range the stage's own planner run
	// reserved, so no second reservation is published.
	candidate, err := m.participant.SealAcceptedSnapshot(
		epoch, operation, composition, authority.AcceptedSnapshotBlockA,
		staged.SnapshotPlan,
	)
	if err != nil {
		return accepted, err
	}
	reserved := []authority.AllocationRef{staged.Record}
	dependency := []authority.AllocationRef{memberRow.Record}
	requestKind := authority.PublisherV2RequestKindCreateModuleConfig
	if err := m.participant.JournalAppendAt(epoch, index, authority.JournalRequest{
		Operation:   operation,
		Publisher:   m.incarnation,
		Epoch:       epoch,
		RequestKind: requestKind,
		Target:      staged.Record.Identity,
		Predecessor: root.Ref,
		Candidate:   candidate,
		Reserved:    reserved,
		Dependency:  dependency,
	}); err != nil {
		return accepted, err
	}
	cell, err := m.participant.ClaimManifestCell(epoch, index, operation)
	if err != nil {
		return accepted, err
	}
	d1, err := m.participant.ClaimReceiptCell(epoch, index, operation, authority.ReceiptD1)
	if err != nil {
		return accepted, err
	}
	d2, err := m.participant.ClaimReceiptCell(epoch, index, operation, authority.ReceiptD2)
	if err != nil {
		return accepted, err
	}
	cohort, err := m.participant.WorkingCohort(epoch)
	if err != nil {
		return accepted, err
	}
	manifest := authority.OperationManifest{
		Operation:     operation,
		Epoch:         epoch,
		Publisher:     m.incarnation,
		RequestKind:   requestKind,
		Target:        staged.Record.Identity,
		Predecessor:   root.Ref,
		Candidate:     candidate,
		Cohort:        cohort,
		RequestDigest: authority.RequestDigest(normalized),
		Reserved:      reserved,
		Dependency:    dependency,
	}
	payload, err := authority.EncodeOperationManifest(manifest)
	if err != nil {
		return accepted, err
	}
	if err := m.participant.SealOperationManifest(
		epoch, index, operation, cell, manifest,
	); err != nil {
		return accepted, err
	}
	if err := m.participant.SealD1Receipt(
		epoch, index, operation, d1, cohort, candidate,
		authority.OperationManifestDigest(payload),
		uint32(len(reserved)), uint32(staged.RecordBytes),
	); err != nil {
		return accepted, err
	}
	if err := m.participant.JournalAdoptD1(epoch, index, operation,
		authority.D1Adoption{Receipt: d1, Cohort: cohort, Index: index},
	); err != nil {
		return accepted, err
	}

	accepted = l3bpb.AcceptedVersion{
		Token: moduleConfigToken(epoch, staged.Record.Identity),
	}
	if err := m.participant.SealD2Receipt(
		epoch, index, operation, d2,
		authority.MutationToken{Epoch: epoch, Identity: staged.Record.Identity},
	); err != nil {
		return l3bpb.AcceptedVersion{}, err
	}
	// The grant is checked inside the acceptance itself: the protection that
	// resolves the manifest, compares the cohort, proves the exact module-config
	// effect and runs the CAS decides the expiry at that instant.
	admission := authority.PermitAdmission{
		Instance:     m.instance,
		Kind:         uint64(authority.PermitKindModuleConfig),
		Name:         name,
		Token:        permit,
		AbsenceStart: observation.AbsenceStart,
		AbsenceEnd:   observation.AbsenceEnd,
	}
	if err := m.participant.JournalAcceptMutation(
		epoch, index, operation, normalized,
		authority.MutationToken{Epoch: epoch, Identity: staged.Record.Identity},
		&admission,
	); err != nil {
		return l3bpb.AcceptedVersion{}, err
	}
	// The proven acceptance is what makes the earlier interval of this pair
	// stale, and only of this pair.
	m.advancePairInterval(permitPair{Name: name, Kind: authority.PermitKindModuleConfig})
	// The incarnation is the sealed role-5 record's own, read back through the
	// protected reader: not the allocation identity, not the token and not the
	// value D2 carries. A read that cannot be proved after the CAS is an
	// unavailability without a retry, never a known refusal.
	read, found, err := m.participant.ReadAcceptedModuleConfig(epoch, name)
	if err != nil {
		// The read is not the write's refusal: only the unavailable sentinel
		// crosses this boundary, and the read error stays diagnostic text.
		return l3bpb.AcceptedVersion{}, fmt.Errorf(
			"the accepted module config cannot be read back: %v: %w",
			err, authority.ErrJournalUnavailable,
		)
	}
	if !found {
		return l3bpb.AcceptedVersion{}, fmt.Errorf(
			"the accepted module config is not in the root: %w",
			authority.ErrJournalUnavailable,
		)
	}
	accepted.Incarnation = binary.BigEndian.AppendUint64(nil, read.Incarnation)

	return accepted, nil
}

// moduleConfigToken encodes the accepted context of one module config: the
// epoch and the record identity, eight bytes each, big-endian.
func moduleConfigToken(epoch, identity uint64) []byte {
	token := binary.BigEndian.AppendUint64(nil, epoch)

	return binary.BigEndian.AppendUint64(token, identity)
}

// CreateVirtualService creates the first version of one virtual service under
// its permit.
//
// The authored message is the source of the accepted export: the codec that owns
// F30 writes it, the payload carries exactly those bytes and one native row per
// authored real, and the version names the payload and the exact parent service
// the accepted snapshot proves. The reservation is proved before the first shared
// write, the permit is checked without consuming it, both records are appended,
// the candidate is sealed, and the acceptance publishes the new root; an earlier
// grant of the same name is then refused by the predecessor binding and by the name
// being present in the accepted snapshot.
func (m *PublisherV2Authority) CreateVirtualService(
	request *l3bpb.CreateVirtualServiceRequest,
) (authority.MutationToken, error) {
	var accepted authority.MutationToken
	if m == nil {
		return accepted, errPublisherV2Detached
	}
	m.mutation.Lock()
	defer m.mutation.Unlock()
	if m.backend == nil || m.participant == nil {
		return accepted, errPublisherV2Detached
	}
	epoch := m.backend.Epoch()
	if epoch == 0 {
		return accepted, errors.New("publisher_v2 authority has no epoch")
	}
	authored := request.GetVs()
	if authored == nil {
		return accepted, errors.New("a virtual service create carries no version")
	}
	if err := authored.Validate(); err != nil {
		return accepted, fmt.Errorf("invalid virtual service: %w", err)
	}
	name := authored.GetName()
	if err := checkCatalogueName(name); err != nil {
		return accepted, err
	}
	parent := authored.GetParent()
	if parent == nil || parent.GetName() == "" ||
		len(parent.GetIncarnation()) != 8 {
		return accepted, errors.New(
			"a virtual service create names no parent service incarnation",
		)
	}
	permit := request.GetPermit()
	if len(permit) != authority.PermitTokenBytes {
		return accepted, fmt.Errorf(
			"permit must be exactly %d bytes, got %d",
			authority.PermitTokenBytes, len(permit),
		)
	}
	// shortcut: require explicit local capacity until the profile can fit defaults.
	slots := uint32(authority.LocalSessionFrontSlots)
	if request.GetInitialSessionSlots() != slots || authored.GetMaxSessionSlots() != 0 {
		return accepted, errors.New("the local profile requires explicit initial_session_slots=16 and no maximum override")
	}
	normalized, err := canonicalRequestBytes(request)
	if err != nil {
		return accepted, err
	}
	authoredReals := authored.GetReals().GetMembers()
	// The export length does not depend on the incarnation values, only on their
	// fixed eight-byte width, so the length is proved from the authored message
	// before any identity is spent.
	probe := authoredExportProbe(authored, slots)
	if probe == nil {
		return accepted, errors.New("the authored export cannot be written")
	}
	plannedLength, geometryErr := authoredExportLength(probe, len(authoredReals))
	if geometryErr != nil {
		return accepted, geometryErr
	}

	root, err := m.participant.ResolveAcceptedSnapshotRoot(epoch)
	if err != nil {
		return accepted, err
	}
	if _, exists := findSnapshotRow(root.VirtualServices, name); exists {
		return accepted, ErrPublisherV2AlreadyExists
	}
	// The parent is the row the accepted snapshot holds and the object the request
	// named: the row gives the exact reference, and the sealed record gives the
	// stable incarnation, which is not the record's own identity.
	parentRow, ok := findSnapshotRow(root.Services, parent.GetName())
	if !ok {
		return accepted, fmt.Errorf(
			"parent service %q is not in the accepted snapshot", parent.GetName(),
		)
	}
	parentRecord, err := m.participant.ResolveServiceRecord(parentRow.Record)
	if err != nil {
		return accepted, err
	}
	if parentRecord.Incarnation != binary.BigEndian.Uint64(parent.GetIncarnation()) {
		return accepted, errors.New(
			"parent service is not at the incarnation the request named",
		)
	}
	observation, ok := m.takePermit(
		permit, name, authority.PermitKindVirtualService,
	)
	if !ok {
		return accepted, ErrPublisherV2PermitRefused
	}
	now, err := authority.MonotonicMilliseconds()
	if err != nil {
		return accepted, err
	}
	if err := m.participant.CheckPermit(
		epoch, m.instance, authority.PermitKindVirtualService, name, permit,
		observation.AbsenceStart, observation.AbsenceEnd, now,
	); err != nil {
		return accepted, ErrPublisherV2PermitRefused
	}
	index, err := m.participant.JournalNextIndex(epoch)
	if err != nil {
		return accepted, err
	}
	operation := index + 1
	roster, err := m.participant.RosterSnapshot(epoch)
	if err != nil {
		return accepted, authority.ErrRosterUnproven
	}
	frontBytes := authority.SessionFrontRecordBytes(slots, uint32(len(roster.Rows)))
	reservedBytes := plannedLength + frontBytes + authority.VirtualServiceRecordBytes
	if frontBytes == 0 || reservedBytes > uint64(^uint32(0)) {
		return accepted, errors.New("session front does not fit the reservation budget")
	}
	plan := []authority.ObjectAppend{
		{
			Reference: 0,
			Block:     authority.VirtualServicePayloadBlock,
			Bytes:     plannedLength,
			TailBytes: uint64(len(probe)),
			Rows:      uint64(len(authoredReals)),
		},
		{
			Reference: 1,
			Block:     authority.SessionFrontBlock,
			Bytes:     frontBytes,
			TailBytes: uint64(slots),
		},
		{
			Reference: 2,
			Block:     authority.VirtualServiceBlock,
			Bytes:     authority.VirtualServiceRecordBytes,
		},
	}
	// The candidate and the object records are reserved together, under one lock:
	// the composition's room, every record's exact length and room, their cells and
	// the identity budget are proved before a single intent is published.
	// The budget is one incarnation per authored real, the version incarnation, the
	// payload, front, version record, candidate and three cells. The journal slot
	// costs none: its identity is its own sequence number.
	planRanges, snapshotRange, err := m.participant.PlanObjectAppends(
		epoch, index, operation, root.Ref, 0,
		authority.AcceptedSnapshotBlockA,
		len(root.Services), len(root.VirtualServices)+1, len(root.ModuleConfigs),
		uint64(len(authoredReals))+8, plan,
	)
	if err != nil {
		return accepted, err
	}
	// One identity per authored real and one for the version: a real's incarnation
	// is one nonzero object identity, and the version's own incarnation is the
	// ownership the payload records.
	states := make([]l3bpb.AcceptedRealState, 0, len(authoredReals))
	rows := make([]authority.RealStateRow, 0, len(authoredReals))
	for position, member := range authoredReals {
		if member.GetKey() == nil {
			return accepted, fmt.Errorf("real %d names no key", position)
		}
		realIncarnation, err := m.participant.ReserveObjectIdentity()
		if err != nil {
			return accepted, err
		}
		// The administrative state is explicit and false: a real that nobody has
		// enabled yet does not take traffic, and both the export and the native row
		// say so rather than relying on a default.
		enabled := false
		weight := member.GetInitialWeight()
		states = append(states, l3bpb.AcceptedRealState{
			Real: &l3bpb.RealRef{
				Key:         member.GetKey(),
				Incarnation: binary.BigEndian.AppendUint64(nil, realIncarnation),
			},
			ConfiguredWeight: weight,
			AdminEnabled:     &enabled,
		})
		rows = append(rows, authority.RealStateRow{
			Incarnation:      realIncarnation,
			ConfiguredWeight: weight,
			AdminEnabled:     false,
		})
	}
	export, err := l3bpb.EncodeVirtualServiceExport(authored, slots, states)
	if err != nil {
		return accepted, err
	}
	payloadBytes, ok := authority.VirtualServicePayloadRecordBytes(
		authority.VirtualServicePayloadShape{
			ExportBytes: uint64(len(export)),
			RealCount:   uint64(len(rows)),
		},
	)
	if !ok || payloadBytes != plannedLength {
		return accepted, errors.New(
			"the payload this create built is not the one it planned",
		)
	}
	vsIncarnation, err := m.participant.ReserveObjectIdentity()
	if err != nil {
		return accepted, err
	}
	payloadRef, err := m.participant.AppendVirtualServicePayload(
		epoch, index, operation, 0, root.Ref, 0,
		authority.VirtualServicePayload{
			OwnerIncarnation: vsIncarnation,
			Export:           export,
			Rows:             rows,
		},
		planRanges[0],
	)
	if err != nil {
		return accepted, err
	}
	frontRef, err := m.participant.AppendSessionFront(epoch, index, operation, 1, vsIncarnation, slots, planRanges[1])
	if err != nil {
		return accepted, err
	}
	version := authority.VirtualServiceRecord{
		Incarnation:        vsIncarnation,
		Name:               name,
		Service:            parentRow.Record,
		ServiceIncarnation: parentRecord.Incarnation,
		Payload:            payloadRef,
		SessionFront:       frontRef,
		ChainGeneration:    1,
		AcceptedSlots:      slots,
	}
	recordRef, err := m.participant.AppendVirtualServiceRecord(
		epoch, index, operation, 2, version, planRanges[2],
	)
	if err != nil {
		return accepted, err
	}
	composition, err := authority.AdvanceAcceptedSnapshot(
		authority.AcceptedSnapshot{
			Predecessor:            root.Ref,
			Services:               root.Services,
			VirtualServices:        root.VirtualServices,
			ModuleConfigs:          root.ModuleConfigs,
			ServiceRevision:        root.ServiceRevision,
			VirtualServiceRevision: root.VirtualServiceRevision,
			ModuleConfigRevision:   root.ModuleConfigRevision,
		},
		authority.SnapshotChange{
			VirtualServices: 1,
			ParentService:   parent.GetName(),
			ParentRecord:    parentRow.Record,
		},
	)
	if err != nil {
		return accepted, err
	}
	// The parent row keeps the member revision the composition advanced; only the
	// list of versions gains its new row.
	composition.VirtualServices = append(composition.VirtualServices,
		authority.SnapshotRow{Name: name, Record: recordRef},
	)
	sort.Slice(composition.VirtualServices, func(first, second int) bool {
		return composition.VirtualServices[first].Name <
			composition.VirtualServices[second].Name
	})
	// The candidate lives in a snapshot arena, not in one of the three object
	// arenas, but its range was reserved by the same plan as the object records, so
	// the seal writes where the plan proved room for exactly these bytes.
	candidate, err := m.participant.SealAcceptedSnapshot(
		epoch, operation, composition, authority.AcceptedSnapshotBlockA,
		snapshotRange,
	)
	if err != nil {
		return accepted, err
	}
	reserved := []authority.AllocationRef{payloadRef, frontRef, recordRef}
	requestKind := PublisherV2RequestKindCreateVirtualService
	if err := m.participant.JournalAppendAt(epoch, index, authority.JournalRequest{
		Operation:   operation,
		Publisher:   m.incarnation,
		Epoch:       epoch,
		RequestKind: requestKind,
		Target:      recordRef.Identity,
		Predecessor: root.Ref,
		Candidate:   candidate,
		Reserved:    reserved,
	}); err != nil {
		return accepted, err
	}
	cell, err := m.participant.ClaimManifestCell(epoch, index, operation)
	if err != nil {
		return accepted, err
	}
	d1, err := m.participant.ClaimReceiptCell(epoch, index, operation, authority.ReceiptD1)
	if err != nil {
		return accepted, err
	}
	d2, err := m.participant.ClaimReceiptCell(epoch, index, operation, authority.ReceiptD2)
	if err != nil {
		return accepted, err
	}
	cohort, err := m.participant.WorkingCohort(epoch)
	if err != nil {
		return accepted, err
	}
	manifest := authority.OperationManifest{
		Operation:     operation,
		Epoch:         epoch,
		Publisher:     m.incarnation,
		RequestKind:   requestKind,
		Target:        recordRef.Identity,
		Predecessor:   root.Ref,
		Candidate:     candidate,
		Cohort:        cohort,
		RequestDigest: authority.RequestDigest(normalized),
		Reserved:      reserved,
	}
	payload, err := authority.EncodeOperationManifest(manifest)
	if err != nil {
		return accepted, err
	}
	if err := m.participant.SealOperationManifest(
		epoch, index, operation, cell, manifest,
	); err != nil {
		return accepted, err
	}
	if err := m.participant.SealD1Receipt(
		epoch, index, operation, d1, cohort, candidate,
		authority.OperationManifestDigest(payload),
		uint32(len(reserved)),
		uint32(reservedBytes),
	); err != nil {
		return accepted, err
	}
	if err := m.participant.JournalAdoptD1(epoch, index, operation,
		authority.D1Adoption{Receipt: d1, Cohort: cohort, Index: index},
	); err != nil {
		return accepted, err
	}

	accepted = authority.MutationToken{Epoch: epoch, Identity: recordRef.Identity}
	if err := m.participant.SealD2Receipt(
		epoch, index, operation, d2, accepted,
	); err != nil {
		return authority.MutationToken{}, err
	}
	// The grant is checked inside the acceptance itself, under the protection that
	// resolves the manifest, compares the cohort and runs the CAS.
	admission := authority.PermitAdmission{
		Instance:     m.instance,
		Kind:         uint64(authority.PermitKindVirtualService),
		Name:         name,
		Token:        permit,
		AbsenceStart: observation.AbsenceStart,
		AbsenceEnd:   observation.AbsenceEnd,
	}
	if err := m.participant.JournalAcceptMutation(
		epoch, index, operation, normalized, accepted, &admission,
	); err != nil {
		return authority.MutationToken{}, err
	}
	// The proven acceptance is what makes the earlier interval of this pair stale,
	// and only of this pair.
	m.advancePairInterval(
		permitPair{Name: name, Kind: authority.PermitKindVirtualService},
	)

	return accepted, nil
}

// authoredExportLength returns the exact payload length of the version this
// request authors.
//
// The incarnation of a real is always eight bytes, so the export length does not
// depend on the identities a create is about to spend; the length is therefore
// proved from the authored message alone, before the reservation is published.
func authoredExportLength(probe []byte, reals int) (uint64, error) {
	bytes, ok := authority.VirtualServicePayloadRecordBytes(
		authority.VirtualServicePayloadShape{
			ExportBytes: uint64(len(probe)),
			RealCount:   uint64(reals),
		},
	)
	if !ok {
		return 0, errors.New("the payload shape has no exact size")
	}

	return bytes, nil
}

// authoredExportProbe writes the export of the authored message with a zero
// incarnation for every real.
//
// Only the length is read from it: every incarnation is one eight-byte value
// whatever its identity, so the length of this body is the length of the body the
// create will seal.
func authoredExportProbe(authored *l3bpb.VirtualService, slots uint32) []byte {
	members := authored.GetReals().GetMembers()
	states := make([]l3bpb.AcceptedRealState, 0, len(members))
	for _, member := range members {
		enabled := false
		states = append(states, l3bpb.AcceptedRealState{
			Real: &l3bpb.RealRef{
				Key:         member.GetKey(),
				Incarnation: make([]byte, 8),
			},
			ConfiguredWeight: member.GetInitialWeight(),
			AdminEnabled:     &enabled,
		})
	}
	probe, err := l3bpb.EncodeVirtualServiceExport(authored, slots, states)
	if err != nil {
		return nil
	}

	return probe
}

// canonicalPolicyFrame is the frozen F22 frame of one policy binding.
//
// It is the three tuple components in their order, each with a big-endian sixteen
// bit length in 1..256, followed by the canonical content of the policy itself. The
// algorithm is the reference one from the prepared-policy path; the numbers are the
// frozen contract, not this file's invention.
func canonicalPolicyFrame(binding *l3bpb.PolicyBinding) ([]byte, error) {
	if binding == nil {
		return nil, errors.New("a policy frame needs a binding")
	}
	content, err := binding.CanonicalContent()
	if err != nil {
		return nil, err
	}
	frame := make([]byte, 0, len(binding.GetSource())+len(binding.GetKey())+
		len(binding.GetRevision())+len(content)+6)
	for _, part := range [][]byte{
		binding.GetSource(), binding.GetKey(), binding.GetRevision(),
	} {
		if len(part) == 0 || len(part) > 256 {
			return nil, errors.New("a policy tuple component is out of range")
		}
		frame = binary.BigEndian.AppendUint16(frame, uint16(len(part)))
		frame = append(frame, part...)
	}

	return append(frame, content...), nil
}

func checkCatalogueName(name string) error {
	if name == "" {
		return errors.New("a create carries no name")
	}
	if len(name) > 79 {
		return errors.New("a name exceeds the canonical bound")
	}
	for index := 0; index < len(name); index++ {
		character := name[index]
		switch {
		case character >= 'A' && character <= 'Z':
		case character >= 'a' && character <= 'z':
		case character >= '0' && character <= '9':
		case character == '_', character == '-', character == '.':
		default:
			return errors.New("a name has a character the catalogue cannot hold")
		}
	}

	return nil
}

// canonicalRequestBytes binds one request to its exact bytes.
//
// The bytes are produced here, from the request this call holds, and are what the
// operation manifest publishes as its requested value.
func canonicalRequestBytes(request proto.Message) ([]byte, error) {
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("encode the request: %w", err)
	}

	return raw, nil
}
