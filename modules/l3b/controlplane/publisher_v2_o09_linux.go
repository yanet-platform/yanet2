package l3b

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// PublisherV2RequestKindUpdateRealServerState is the request kind the operation
// manifest carries for an accepted-root mutation.
//
// Nothing interprets the number beyond equality: the record, the manifest and the
// D1 receipt each copy it, and the acceptance compares them. It is named so the
// producer and the checks cannot drift apart.
const PublisherV2RequestKindUpdateRealServerState uint64 = 2

// mutationTokenBytes is the exact token length of Design 3.1: the epoch and one
// nonzero identity, each eight bytes big-endian.
const mutationTokenBytes = 16

// The two semantic answers of one update, kept apart from the journal errors: a
// target whose key this version does not have is not found, and a target whose key
// exists at another incarnation is a precondition that no longer holds.
var (
	ErrPublisherV2KeyNotFound = errors.New(
		"publisher_v2: target key is not in the accepted version",
	)
	ErrPublisherV2IncarnationStale = errors.New(
		"publisher_v2: target incarnation is stale",
	)
)

// UpdateRealServerState drives one O09 mutation from the control plane.
//
// The whole reservation is proved before the first shared change: the current
// accepted snapshot names the service, that sealed version names its payload, the
// payload declares the exact length of the successor, and the plan proves the
// length, the room and the uniqueness of every cell before any cell is published.
// The payload length is then proved again by the append itself, so the
// reservation and the write cannot describe different ranges.
//
// The call is serialized per authority: the plan names the next journal slot and
// the record has to take exactly that slot, so two concurrent mutations would
// otherwise plan against the same sequence.
func (m *PublisherV2Authority) UpdateRealServerState(
	request *l3bpb.UpdateRealServerStateRequest,
) (accepted authority.MutationToken, err error) {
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
	// The targets are validated as F03 keys before anything is resolved: the shape
	// of a target cannot depend on the inventory it names, and a malformed request
	// must not read a version, a token or a record.
	keys, incarnations, enabled, err := canonicalTargets(request)
	if err != nil {
		return accepted, err
	}
	if err := l3bpb.ValidateObjectName(request.GetName()); err != nil {
		return accepted, err
	}
	token := request.GetExpectedToken()
	if len(token) != mutationTokenBytes {
		return accepted, fmt.Errorf(
			"expected_token must be exactly %d bytes, got %d",
			mutationTokenBytes, len(token),
		)
	}
	if binary.BigEndian.Uint64(token[0:8]) != epoch {
		return accepted, errors.New(
			"expected_token names another epoch",
		)
	}
	expected := binary.BigEndian.Uint64(token[8:16])
	// Validation is finished before anything is encoded or read: the canonical
	// bytes are the value this call will bind, and they are produced from the
	// request it holds, never from a caller supplied digest.
	normalized, err := CanonicalUpdateRealServerState(request)
	if err != nil {
		return accepted, err
	}

	root, err := m.participant.ResolveAcceptedSnapshotRoot(epoch)
	if err != nil {
		return accepted, err
	}
	// One mutation changes one version, so the row it names is a row of the
	// version section: a service row carries the member revision and a version
	// row carries none, and the two kinds are never interchangeable.
	version, ok := findSnapshotRow(root.VirtualServices, request.GetName())
	if !ok {
		return accepted, fmt.Errorf(
			"service %q has no version in the accepted snapshot",
			request.GetName(),
		)
	}
	// The token names the version the caller expects to replace; a mismatch is a
	// precondition failure, not a mutation.
	if version.Record.Identity != expected {
		return accepted, fmt.Errorf(
			"service %q is not at the expected token", request.GetName(),
		)
	}
	previous, err := m.participant.ResolveVirtualServiceRecord(version.Record)
	if err != nil {
		return accepted, err
	}
	if previous.Name != request.GetName() {
		return accepted, errors.New("sealed record names another service")
	}
	// The version has to belong to a service of this inventory: the pair it
	// names is the row of the service section that owns it.
	if !hasSnapshotRef(root.Services, previous.Service) {
		return accepted, errors.New(
			"the sealed version names a service the inventory does not hold",
		)
	}
	current, err := m.participant.ResolveVirtualServicePayload(previous.Payload)
	if err != nil {
		return accepted, err
	}
	rows := current.Rows
	// Each target is found by its F03 key in the authored real list of the sealed
	// export, and only then is the incarnation of that exact row compared. The list
	// is never searched by incarnation, a diagnostic order is never used as the
	// position of a real, and a version without a proved list cannot be changed.
	changed, exported, err := bindRealTargets(
		current.Export, rows, keys, incarnations, enabled,
	)
	if err != nil {
		return accepted, err
	}
	if changed == 0 {
		// Nothing to write: every target already holds the requested state, so the
		// answer is the version the inventory currently holds and no cell, no
		// record and no receipt is touched.
		return authority.MutationToken{Epoch: epoch, Identity: version.Record.Identity}, nil
	}
	if err := m.participant.ProveSessionFront(epoch, version.Record, previous.SessionFront); err != nil {
		return accepted, err
	}
	payloadBytes, ok := authority.VirtualServicePayloadRecordBytes(
		authority.VirtualServicePayloadShape{
			ExportBytes: uint64(len(exported)),
			RealCount:   uint64(len(rows)),
		},
	)
	if !ok {
		return accepted, errors.New("the payload shape has no exact size")
	}
	// The plan names the slot the record will take, so the sequence is read now
	// and the append below has to take exactly it.
	index, err := m.participant.JournalNextIndex(epoch)
	if err != nil {
		return accepted, err
	}
	// The operation is the record's own number in this epoch: the reserved slot
	// plus one, because the first slot is slot zero and an operation is nonzero.
	operation := index + 1
	plan := []authority.ObjectAppend{
		{
			Reference:   0,
			Block:       authority.VirtualServicePayloadBlock,
			Bytes:       payloadBytes,
			TailBytes:   uint64(len(exported)),
			Rows:        uint64(len(rows)),
			Predecessor: previous.Payload,
		},
		{
			Reference: 1,
			Block:     authority.VirtualServiceBlock,
			Bytes:     authority.VirtualServiceRecordBytes,
		},
	}
	// The candidate keeps the composition of the version it replaces, so the counts
	// are the current ones; the budget is the payload, the record, the candidate and
	// the three cells. The journal slot costs no identity: its own number is its
	// identity.
	planRanges, snapshotRange, err := m.participant.PlanObjectAppends(
		epoch, index, operation, root.Ref, version.Record.Identity,
		authority.AcceptedSnapshotBlockA,
		len(root.Services), len(root.VirtualServices), len(root.ModuleConfigs),
		6, plan,
	)
	if err != nil {
		return accepted, err
	}
	// Until the journal slot exists nothing can name this plan: a failure below
	// releases it, so the same index is plannable again and an idle stop is clean.
	planned := true
	defer func() {
		if planned {
			err = errors.Join(err, m.participant.CancelObjectAppends(
				epoch, index, operation, plan,
			))
		}
	}()
	if publisherV2AfterPlanFault != nil {
		if err := publisherV2AfterPlanFault(); err != nil {
			return accepted, err
		}
	}
	payloadRef, err := m.participant.AppendVirtualServicePayload(
		epoch, index, operation, 0, root.Ref, version.Record.Identity,
		authority.VirtualServicePayload{
			Predecessor:      previous.Payload,
			OwnerIncarnation: m.incarnation,
			Export:           exported,
			Rows:             rows,
		},
		planRanges[0],
	)
	if err != nil {
		return accepted, err
	}
	successor, err := authority.SuccessorVirtualService(previous, version.Record.Location)
	if err != nil {
		return accepted, err
	}
	successor.Payload = payloadRef
	recordRef, err := m.participant.AppendVirtualServiceRecord(
		epoch, index, operation, 1, successor, planRanges[1],
	)
	if err != nil {
		return accepted, err
	}
	// The successor replaces one row of the version section and copies the service
	// section unchanged: the owning service is proved by the parent link, but its
	// row and its revision are not this operation's to rewrite.
	virtualServices, ok := replaceVersionRow(root.VirtualServices, version, recordRef)
	if !ok {
		return accepted, errors.New("the version row is not in the inventory")
	}
	candidate, err := m.participant.SealAcceptedSnapshot(
		epoch, operation, authority.AcceptedSnapshot{
			Predecessor:     root.Ref,
			Services:        root.Services,
			VirtualServices: virtualServices,
			ModuleConfigs:   root.ModuleConfigs,
			// This operation replaces one record, not a membership, so none of the
			// three revisions moves: they count the inventory a reader sees, and
			// that inventory is the same set of members.
			ServiceRevision:        root.ServiceRevision,
			VirtualServiceRevision: root.VirtualServiceRevision,
			ModuleConfigRevision:   root.ModuleConfigRevision,
		},
		authority.AcceptedSnapshotBlockA, snapshotRange,
	)
	if err != nil {
		return accepted, err
	}
	reserved := []authority.AllocationRef{payloadRef, recordRef}
	dependency := []authority.AllocationRef{previous.SessionFront}
	requestKind := PublisherV2RequestKindUpdateRealServerState
	if err := m.participant.JournalAppendAt(epoch, index, authority.JournalRequest{
		Operation:   operation,
		Publisher:   m.incarnation,
		Epoch:       epoch,
		RequestKind: requestKind,
		Target:      version.Record.Identity,
		Predecessor: root.Ref,
		Candidate:   candidate,
		Reserved:    reserved,
		Dependency:  dependency,
	}); err != nil {
		return accepted, err
	}
	// The journal now names this composition; from here the slot owns it and the
	// stop path drops it, so the plan must not be released.
	planned = false
	// Every receipt cell is claimed while the record is still reserved, and only
	// then sealed: a claim against a phase the operation already left would be a
	// write to a prepared receipt.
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
		Target:        version.Record.Identity,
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
		uint32(len(reserved)), uint32(authority.VirtualServiceRecordBytes+payloadBytes),
	); err != nil {
		return accepted, err
	}
	if err := m.participant.JournalAdoptD1(epoch, index, operation,
		authority.D1Adoption{Receipt: d1, Cohort: cohort, Index: index},
	); err != nil {
		return accepted, err
	}
	// The accepted result names the object this mutation produced: the immutable
	// virtual service version it sealed, not a value from the caller and not the
	// catalogue root. The epoch is the one this authority owns, so the pair is
	// derived from the operation's own outcome.
	accepted = authority.MutationToken{Epoch: epoch, Identity: recordRef.Identity}
	if err := m.participant.SealD2Receipt(
		epoch, index, operation, d2, accepted,
	); err != nil {
		return authority.MutationToken{}, err
	}
	if err := m.participant.JournalAcceptMutation(
		epoch, index, operation, normalized, accepted, nil,
	); err != nil {
		return authority.MutationToken{}, err
	}

	return accepted, nil
}

// findSnapshotRow returns the row the accepted snapshot holds for one name.
func findSnapshotRow(rows []authority.SnapshotRow, name string) (authority.SnapshotRow, bool) {
	for _, row := range rows {
		if row.Name == name {
			return row, true
		}
	}

	return authority.SnapshotRow{}, false
}

// hasSnapshotRef reports whether the section holds exactly this reference.
func hasSnapshotRef(rows []authority.SnapshotRow, ref authority.AllocationRef) bool {
	for _, row := range rows {
		if row.Record == ref {
			return true
		}
	}

	return false
}

// canonicalTargets validates every target before anything is resolved.
//
// The F03 key of a real is the destination address followed by the optional port,
// and the address length encodes the family. Every key is read and proved here,
// for every target, in the authored order: the key is the identity the caller
// states, and a key named twice would let one target stand for another.
func canonicalTargets(
	request *l3bpb.UpdateRealServerStateRequest,
) ([]string, []uint64, []bool, error) {
	targets := request.GetTargets()
	keys := make([]string, 0, len(targets))
	incarnations := make([]uint64, 0, len(targets))
	enabled := make([]bool, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		real := target.GetReal()
		if real == nil {
			return nil, nil, nil, errors.New("a target has no real")
		}
		key, err := canonicalRealKey(real.GetKey())
		if err != nil {
			return nil, nil, nil, err
		}
		incarnation := real.GetIncarnation()
		if len(incarnation) != 8 {
			return nil, nil, nil, errors.New(
				"real incarnation must be exactly 8 bytes",
			)
		}
		if target.Enabled == nil {
			return nil, nil, nil, errors.New(
				"a target without enabled states nothing to apply",
			)
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, nil, nil, errors.New("a target key is named twice")
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
		incarnations = append(incarnations, binary.BigEndian.Uint64(incarnation))
		enabled = append(enabled, target.GetEnabled())
	}

	return keys, incarnations, enabled, nil
}

// canonicalRealKey is the F03 key of one real in the form this package compares.
//
// The key is the destination address followed by the optional port, and the
// address length encodes the family. A key that cannot name a real is refused
// here, before it is compared with anything.
func canonicalRealKey(key *l3bpb.RealKey) (string, error) {
	if key == nil {
		return "", errors.New("a target has no real key")
	}
	// The shared v2 validator owns the F03 domain, so a key this build would not
	// accept as configuration is not compared as an inventory key either.
	if err := key.Validate(); err != nil {
		return "", fmt.Errorf("invalid real key: %w", err)
	}

	return formatRealKey(key.GetDestinationAddress(), key.Port)
}

// formatRealKey is the comparison form of one destination and its optional port.
//
// Presence is part of the key: an absent port and an explicit zero are two
// different F03 keys (validate.go and the export codec treat them that way), so the
// comparison keeps them apart instead of folding both to the same text.
func formatRealKey(address []byte, port *uint32) (string, error) {
	if len(address) != 4 && len(address) != 16 {
		return "", errors.New("a real key address must be 4 or 16 bytes")
	}
	family := byte(4)
	if len(address) == 16 {
		family = 6
	}
	rendered := "-"
	if port != nil {
		if *port > 65535 {
			return "", errors.New("a real key port is out of range")
		}
		rendered = strconv.FormatUint(uint64(*port), 10)
	}

	return fmt.Sprintf("%d/%x/%s", family, address, rendered), nil
}

// bindRealTargets finds every target by its key in the sealed export and applies
// the requested state to the exact row that key names.
//
// The sealed export is the version 1 body of the accepted read (F30): field 1 is
// the protobuf descriptor whose authored real list is the order of the native
// rows, field 2 is the slot count and field 3 is the diagnostic real state. The
// key to position binding comes from the authored list, never from the order of
// the request. For every row the diagnostic entry of the same key has to name the
// same incarnation, weight and administrative state, so a version whose export
// does not describe its own rows has no proved chain and is refused before
// anything changes.
//
// The diagnostics carry the administrative state, so this mutation cannot copy the
// previous export byte for byte: when a row changes, the answer is the same body
// re-encoded by the same codec, with the descriptor, the slot count and the
// canonical order preserved.
func bindRealTargets(
	export []byte,
	rows []authority.RealStateRow,
	keys []string,
	incarnations []uint64,
	enabled []bool,
) (int, []byte, error) {
	if len(export) == 0 {
		return 0, nil, errors.New(
			"the sealed version carries no export to bind a real key to",
		)
	}
	descriptor, actualSlots, reals, err := l3bpb.DecodeVirtualServiceExport(export)
	if err != nil {
		return 0, nil, err
	}
	members := descriptor.GetReals().GetMembers()
	if len(members) != len(rows) || len(reals) != len(rows) {
		return 0, nil, errors.New(
			"the sealed export does not describe one real per native row",
		)
	}
	// The authored order of the descriptor is the position of a row.
	positions := make(map[string]int, len(members))
	for position, member := range members {
		key, err := canonicalRealKey(member.GetKey())
		if err != nil {
			return 0, nil, fmt.Errorf("export real %d: %w", position, err)
		}
		if _, duplicate := positions[key]; duplicate {
			return 0, nil, fmt.Errorf("the sealed export repeats real key %s", key)
		}
		positions[key] = position
	}
	diagnostics := make(map[string]int, len(reals))
	for position, real := range reals {
		key, err := canonicalRealKey(real.Real.GetKey())
		if err != nil {
			return 0, nil, fmt.Errorf("export real_state %d: %w", position, err)
		}
		if _, duplicate := diagnostics[key]; duplicate {
			return 0, nil, fmt.Errorf(
				"the sealed export states real key %s twice", key,
			)
		}
		diagnostics[key] = position
	}
	// Every row is proved against the diagnostic entry of its own key before a
	// target is applied, so an export that does not describe its rows is refused
	// as a whole rather than half-trusted.
	for position, member := range members {
		key, err := canonicalRealKey(member.GetKey())
		if err != nil {
			return 0, nil, err
		}
		at, ok := diagnostics[key]
		if !ok {
			return 0, nil, fmt.Errorf(
				"the sealed export has no state for real key %s", key,
			)
		}
		real := reals[at]
		incarnation := real.Real.GetIncarnation()
		if len(incarnation) != 8 ||
			binary.BigEndian.Uint64(incarnation) != rows[position].Incarnation ||
			real.ConfiguredWeight != rows[position].ConfiguredWeight ||
			real.AdminEnabled == nil ||
			*real.AdminEnabled != rows[position].AdminEnabled {
			return 0, nil, fmt.Errorf(
				"the sealed export state of real key %s does not describe its row",
				key,
			)
		}
	}
	// Every target is resolved and proved before the first row is written, so a
	// refused target leaves the local copy untouched as well.
	resolved := make([]int, len(keys))
	stated := make([]int, len(keys))
	for target := range keys {
		position, ok := positions[keys[target]]
		if !ok {
			return 0, nil, ErrPublisherV2KeyNotFound
		}
		if rows[position].Incarnation != incarnations[target] {
			return 0, nil, ErrPublisherV2IncarnationStale
		}
		resolved[target] = position
		stated[target] = diagnostics[keys[target]]
	}
	changed := 0
	for target := range resolved {
		position := resolved[target]
		if rows[position].AdminEnabled == enabled[target] {
			continue
		}
		rows[position].AdminEnabled = enabled[target]
		value := enabled[target]
		reals[stated[target]].AdminEnabled = &value
		changed++
	}
	if changed == 0 {
		return 0, nil, nil
	}
	rewritten, err := l3bpb.EncodeVirtualServiceExport(descriptor, actualSlots, reals)
	if err != nil {
		return 0, nil, fmt.Errorf("re-encode the accepted export: %w", err)
	}

	return changed, rewritten, nil
}

// replaceVersionRow returns the version section with the target row replaced by
// the record this operation sealed.
//
// The version row keeps its own zero revision; only the service that owns it
// carries a member revision.
func replaceVersionRow(
	rows []authority.SnapshotRow, previous authority.SnapshotRow,
	record authority.AllocationRef,
) ([]authority.SnapshotRow, bool) {
	out := make([]authority.SnapshotRow, len(rows))
	copy(out, rows)
	for index := range out {
		if out[index].Record == previous.Record {
			out[index].Record = record

			return out, true
		}
	}

	return nil, false
}
