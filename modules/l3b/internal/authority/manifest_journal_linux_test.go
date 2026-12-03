package authority_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Test_InstanceParticipant_ManifestBindsOperation verifies the manifest of one
// operation on a real mapped writer: the cell, the composition, both digests,
// the working cohort and the exact repeat.
//
// The chain runs to an adopted D1 because the pre-CAS check runs on D1_ADOPTED
// and reads the receipt the record adopted. The cohort is the dataplane's block-7
// roster, so the launch has two participants: the dataplane child claims and
// keeps the roster, the control plane runs the operation.
func Test_InstanceParticipant_ManifestBindsOperation(t *testing.T) {
	const cpMarker = "l3b-manifest-cp"
	const dpMarker = "l3b-manifest-dp"
	profile, receipts, capacity := publisherV2TestLaunch(t)

	switch os.Args[len(os.Args)-1] {
	case dpMarker:
		// The dataplane participant claims block 7 and keeps the claim alive
		// while the control plane runs: the cohort has to be the working roster,
		// not a record the publisher names.
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		require.NoError(t, backing.Close())
		require.NoError(t, participant.Enter(authority.PublisherV2DataplaneSlot, 1, incarnation))
		require.NoError(t, participant.ClaimPublisherV2Roster(1, 1))
		_, err = os.Stdout.WriteString("l3b roster claimed\n")
		require.NoError(t, err)
		// Hold the claim until the control plane is done: the parent closes
		// stdin to end this participant.
		_, _ = io.Copy(io.Discard, os.Stdin)
		require.NoError(t, participant.Close())
		return
	case cpMarker:
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, participant.Close()) })
		require.NoError(t, backing.Close())
		require.NoError(t, participant.Enter(authority.PublisherV2ControlplaneSlot, 1, incarnation))
		require.NoError(t, participant.PinBlock11Capacity(receipts))
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.NoError(t, participant.ClaimReceiptArena(1))
		require.NoError(t, participant.ClaimSnapshotArena(1, authority.AcceptedSnapshotBlockA))
		predecessor, err := participant.BootstrapAcceptedSnapshotRoot(1)
		require.NoError(t, err)
		require.NoError(t, participant.AdmitWriter(1))

		// The layout is one computation: the manifest array starts inside block
		// 11 and every cell is one derived step.
		geometry, ok := authority.Block11LayoutOf(receipts)
		require.True(t, ok)
		require.NotZero(t, geometry.ManifestOffset)

		requestBytes := []byte("canonical request bytes")
		requestDigest := authority.RequestDigest(requestBytes)
		reserved := []authority.AllocationRef{{Location: 0x7000, Identity: 0x71}}

		candidate, err := participant.SealAcceptedSnapshot(1, 100,
			authority.AcceptedSnapshot{
				Predecessor:            predecessor,
				Services:               []authority.SnapshotRow{{Name: "alpha", Record: authority.AllocationRef{Location: 0x2000, Identity: 0x21}, MemberRevision: 7}},
				ServiceRevision:        2,
				VirtualServiceRevision: 1,
				ModuleConfigRevision:   1,
			}, authority.AcceptedSnapshotBlockA,
			planSnapshotRows(t, participant, 100, predecessor, 1, 0, 0))
		require.NoError(t, err)
		index, err := participant.JournalAppend(1, authority.JournalRequest{
			Operation:   100,
			Publisher:   incarnation,
			Epoch:       1,
			RequestKind: 2,
			Target:      0x21,
			Predecessor: predecessor,
			Candidate:   candidate,
			Reserved:    reserved,
		})
		require.NoError(t, err)
		cell, err := participant.ClaimManifestCell(1, index, 100)
		require.NoError(t, err)
		require.NotZero(t, cell.Location)
		require.NotZero(t, cell.Identity)
		// A cell is claimed once: the same cell cannot be claimed twice, so a
		// second manifest cannot take this operation's cell.
		_, err = participant.ClaimManifestCell(1, index, 100)
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		// Every receipt cell of the operation is claimed while the slot is still
		// reserved; sealing happens later, so a claim cannot be made against a
		// phase the operation already left.
		d1, err := participant.ClaimReceiptCell(1, index, 100, authority.ReceiptD1)
		require.NoError(t, err)
		d2, err := participant.ClaimReceiptCell(1, index, 100, authority.ReceiptD2)
		require.NoError(t, err)

		// The cohort is the working roster, resolved independently of the
		// manifest and of D1.
		cohort, err := participant.WorkingCohort(1)
		require.NoError(t, err)
		require.NotZero(t, cohort.Location)
		require.NotZero(t, cohort.Identity)

		manifest := authority.OperationManifest{
			Operation:     100,
			Epoch:         1,
			Publisher:     incarnation,
			RequestKind:   2,
			Target:        0x21,
			Predecessor:   predecessor,
			Candidate:     candidate,
			Cohort:        cohort,
			RequestDigest: requestDigest,
			Reserved:      reserved,
		}
		require.NoError(t, participant.SealOperationManifest(1, index, 100, cell, manifest))

		// An exact repeat writes nothing and publishes nothing new.
		before, err := participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(2), before.Phase)
		require.NoError(t, participant.SealOperationManifest(1, index, 100, cell, manifest))
		after, err := participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, before.Manifest, after.Manifest)
		require.Equal(t, before.Phase, after.Phase)

		// The cell of another slot is not this manifest's cell.
		require.ErrorIs(t, participant.SealOperationManifest(1, index, 100,
			authority.ReceiptCell{Location: cell.Location + 688, Identity: cell.Identity},
			manifest), authority.ErrJournalRefused)
		// The identity of another operation is not this cell's identity.
		require.ErrorIs(t, participant.SealOperationManifest(1, index, 100,
			authority.ReceiptCell{Location: cell.Location, Identity: cell.Identity + 1},
			manifest), authority.ErrJournalRefused)
		// A manifest that describes another reservation is refused, not stored.
		other := manifest
		other.Reserved = []authority.AllocationRef{{Location: 0x7002, Identity: 0x73}}
		require.ErrorIs(t, participant.SealOperationManifest(1, index, 100, cell, other),
			authority.ErrJournalRefused)

		// The manifest resolves with the composition the record names.
		resolved, err := participant.ResolveOperationManifest(1, index)
		require.NoError(t, err)
		require.Equal(t, manifest.Operation, resolved.Operation)
		require.Equal(t, manifest.Reserved, resolved.Reserved)
		require.Equal(t, manifest.Candidate, resolved.Candidate)

		payload, err := authority.EncodeOperationManifest(manifest)
		require.NoError(t, err)
		digest := authority.OperationManifestDigest(payload)

		// D1 is not sealed over a cohort nobody proved.
		require.ErrorIs(t, participant.SealD1Receipt(1, index, 100, d1,
			authority.AllocationRef{Location: cohort.Location, Identity: cohort.Identity + 1},
			candidate, digest, uint32(len(reserved)), uint32(32+len(payload))),
			authority.ErrCohortUnproven)
		require.NoError(t, participant.SealD1Receipt(1, index, 100, d1,
			cohort, candidate, digest, uint32(len(reserved)), uint32(32+len(payload))))

		// Before adoption the protected check does not run at all.
		require.ErrorIs(t,
			participant.VerifyOperationManifestBeforeCAS(1, index, requestBytes, d1),
			authority.ErrJournalRefused)

		require.NoError(t, participant.JournalAdoptD1(1, index, 100,
			authority.D1Adoption{Receipt: d1, Cohort: cohort, Index: index}))

		// Both links hold before the single CAS.
		require.NoError(t, participant.VerifyOperationManifestBeforeCAS(1, index, requestBytes, d1))
		// A different requested value is not this operation's request.
		require.ErrorIs(t,
			participant.VerifyOperationManifestBeforeCAS(1, index, []byte("other request"), d1),
			authority.ErrManifestRequest)
		// A receipt that is not the adopted one is a different refusal from a
		// digest mismatch, and it is reported before the bytes are read.
		require.ErrorIs(t,
			participant.VerifyOperationManifestBeforeCAS(1, index, requestBytes,
				authority.AllocationRef{Location: d1.Location, Identity: d1.Identity + 1}),
			authority.ErrD1Foreign)

		// A fully prepared entry is accepted exactly once: the token is the one
		// the check answers with, and the root moves from the predecessor to the
		// sealed candidate.
		token := authority.MutationToken{Epoch: 1, Identity: candidate.Identity}
		rootBefore, ok := participant.AcceptedSnapshotRoot(1)
		require.True(t, ok)
		require.Equal(t, predecessor, rootBefore)
		require.NoError(t, participant.SealD2Receipt(1, index, 100, d2, token))
		require.NoError(t, participant.JournalAcceptMutation(1, index, 100, requestBytes, token, nil))
		rootAfter, ok := participant.AcceptedSnapshotRoot(1)
		require.True(t, ok)
		require.Equal(t, candidate, rootAfter)
		accepted, err := participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(authority.JournalAccepted), accepted.Phase)
		require.Equal(t, token, accepted.Accepted)

		// The second operation proves the same rule across operations: its own
		// receipt is adopted, and the first operation's D1 is foreign to it.
		candidate101, err := participant.SealAcceptedSnapshot(1, 101,
			authority.AcceptedSnapshot{
				Predecessor:            candidate,
				Services:               []authority.SnapshotRow{{Name: "alpha", Record: authority.AllocationRef{Location: 0x2000, Identity: 0x21}, MemberRevision: 7}},
				ServiceRevision:        2,
				VirtualServiceRevision: 1,
				ModuleConfigRevision:   1,
			}, authority.AcceptedSnapshotBlockA,
			planSnapshotRows(t, participant, 101, candidate, 1, 0, 0))
		require.NoError(t, err)
		index101, err := participant.JournalAppend(1, authority.JournalRequest{
			Operation:   101,
			Publisher:   incarnation,
			Epoch:       1,
			RequestKind: 2,
			Target:      0x21,
			Predecessor: candidate,
			Candidate:   candidate101,
			Reserved:    reserved,
		})
		require.NoError(t, err)
		cell101, err := participant.ClaimManifestCell(1, index101, 101)
		require.NoError(t, err)
		d101, err := participant.ClaimReceiptCell(1, index101, 101, authority.ReceiptD1)
		require.NoError(t, err)
		manifest101 := manifest
		manifest101.Operation = 101
		manifest101.Predecessor = candidate
		manifest101.Candidate = candidate101
		require.NoError(t, participant.SealOperationManifest(1, index101, 101, cell101, manifest101))
		// A receipt cannot be sealed over another digest at all, so a D1 that
		// disagrees with its own manifest is refused where it is written.
		wrong := digest
		wrong[0] ^= 0xff
		require.ErrorIs(t, participant.SealD1Receipt(1, index101, 101, d101,
			cohort, candidate101, wrong, uint32(len(reserved)), 0),
			authority.ErrManifestDigest)
		payload101, err := authority.EncodeOperationManifest(manifest101)
		require.NoError(t, err)
		require.NoError(t, participant.SealD1Receipt(1, index101, 101, d101,
			cohort, candidate101, authority.OperationManifestDigest(payload101),
			uint32(len(reserved)), 0))
		require.NoError(t, participant.JournalAdoptD1(1, index101, 101,
			authority.D1Adoption{Receipt: d101, Cohort: cohort, Index: index101}))
		// The first operation's D1 is not the second operation's receipt.
		require.ErrorIs(t,
			participant.VerifyOperationManifestBeforeCAS(1, index101, requestBytes, d1),
			authority.ErrD1Foreign)

		// A slot that names no manifest is refused before anything is compared.
		candidate102, err := participant.SealAcceptedSnapshot(1, 102,
			authority.AcceptedSnapshot{
				Predecessor:            candidate101,
				Services:               []authority.SnapshotRow{{Name: "alpha", Record: authority.AllocationRef{Location: 0x2000, Identity: 0x21}, MemberRevision: 7}},
				ServiceRevision:        2,
				VirtualServiceRevision: 1,
				ModuleConfigRevision:   1,
			}, authority.AcceptedSnapshotBlockA,
			planSnapshotRows(t, participant, 102, candidate101, 1, 0, 0))
		require.NoError(t, err)
		otherIndex, err := participant.JournalAppend(1, authority.JournalRequest{
			Operation:   102,
			Publisher:   incarnation,
			Epoch:       1,
			RequestKind: 2,
			Target:      0x21,
			Predecessor: candidate101,
			Candidate:   candidate102,
			Reserved:    reserved,
		})
		require.NoError(t, err)
		_, err = participant.ResolveOperationManifest(1, otherIndex)
		require.ErrorIs(t, err, authority.ErrJournalRefused)

		// A manifest that names another cohort cannot carry D1, even when the
		// proven roster pair is passed as a separate argument: the receipt binds
		// the composition the manifest itself names.
		candidate103, err := participant.SealAcceptedSnapshot(1, 103,
			authority.AcceptedSnapshot{
				Predecessor:            candidate102,
				Services:               []authority.SnapshotRow{{Name: "alpha", Record: authority.AllocationRef{Location: 0x2000, Identity: 0x21}, MemberRevision: 7}},
				ServiceRevision:        2,
				VirtualServiceRevision: 1,
				ModuleConfigRevision:   1,
			}, authority.AcceptedSnapshotBlockA,
			planSnapshotRows(t, participant, 103, candidate102, 1, 0, 0))
		require.NoError(t, err)
		index103, err := participant.JournalAppend(1, authority.JournalRequest{
			Operation:   103,
			Publisher:   incarnation,
			Epoch:       1,
			RequestKind: 2,
			Target:      0x21,
			Predecessor: candidate102,
			Candidate:   candidate103,
			Reserved:    reserved,
		})
		require.NoError(t, err)
		cell103, err := participant.ClaimManifestCell(1, index103, 103)
		require.NoError(t, err)
		d103, err := participant.ClaimReceiptCell(1, index103, 103, authority.ReceiptD1)
		require.NoError(t, err)
		foreignCohort := manifest
		foreignCohort.Operation = 103
		foreignCohort.Predecessor = candidate102
		foreignCohort.Candidate = candidate103
		foreignCohort.Cohort = authority.AllocationRef{
			Location: cohort.Location, Identity: cohort.Identity + 1,
		}
		require.NoError(t, participant.SealOperationManifest(1, index103, 103, cell103, foreignCohort))
		foreignPayload, err := authority.EncodeOperationManifest(foreignCohort)
		require.NoError(t, err)
		require.ErrorIs(t, participant.SealD1Receipt(1, index103, 103, d103,
			cohort, candidate103, authority.OperationManifestDigest(foreignPayload),
			uint32(len(reserved)), 0), authority.ErrCohortUnproven)

		_, err = os.Stdout.WriteString("l3b manifest bound\n")
		require.NoError(t, err)
		return
	}

	runPublisherV2Launch(t, profile, cpMarker, dpMarker, "l3b manifest bound\n")
}

// publisherV2TestLaunch is the explicit geometry of these checks: fourteen
// blocks, the receipt and writer blocks at their canonical sizes, everything else
// at 1024 bytes. No figure here is the startup profile.
func publisherV2TestLaunch(
	t *testing.T,
) (*authority.InstanceProfile, authority.Block11Capacity, authority.Block12Capacity) {
	t.Helper()
	capacity := authority.Block12Capacity{
		Permits:           8,
		MutationSlots:     4,
		TargetHeads:       4,
		HealthAssignments: 2,
		HealthStreams:     1,
		HealthCheckers:    2,
		HealthOutcomes:    2,
		HealthObligations: 1,
	}
	receipts := authority.Block11Capacity{MutationSlots: 4, EpochRecoveries: 1}
	receiptBytes, ok := authority.Block11Bytes(receipts)
	require.True(t, ok)
	writerBytes, ok := authority.Block12Bytes(capacity)
	require.True(t, ok)
	blocks := make([]uint64, authority.PublisherV2Blocks)
	for index := range blocks {
		blocks[index] = 1024
	}
	blocks[authority.PublisherV2ReceiptBlock] = receiptBytes
	blocks[authority.PublisherV2WriterBlock] = writerBytes
	blocks[authority.PublisherV2ReadyBlock] = authority.PublisherV2RosterBytes(1)
	blocks[5] = 352
	profile, err := authority.NewInstanceProfile(
		29, 2, 1, authority.PublisherV2Blocks, blocks,
	)
	require.NoError(t, err)

	return profile, receipts, capacity
}

// runPublisherV2Launch starts one dataplane participant and one control-plane
// participant of one instance, waits until each reports, and checks both exits.
//
// Each check that needs an acceptance runs in its own launch: the two acceptance
// cases must not share a journal, because one of them closes the admission and a
// closed admission forbids every later write of that slot.
func runPublisherV2Launch(
	t *testing.T, profile *authority.InstanceProfile,
	cpMarker, dpMarker, done string,
) {
	t.Helper()
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	executable, err := os.Executable()
	require.NoError(t, err)

	// The dataplane participant claims the working roster first and keeps it.
	dpInput, dpInputWrite, err := os.Pipe()
	require.NoError(t, err)
	defer dpInput.Close()
	dpReady, dpOutput, err := os.Pipe()
	require.NoError(t, err)
	defer dpReady.Close()
	defer dpOutput.Close()
	dpArguments := []string{executable, "-test.run=^" + t.Name() + "$", "--", dpMarker}
	dp, err := owner.StartParticipant(
		authority.PublisherV2DataplaneSlot, executable, dpArguments,
		[3]*os.File{dpInput, dpOutput, dpOutput},
	)
	if dp != nil {
		t.Cleanup(func() {
			_ = dp.Kill()
			_, _ = dp.Wait()
		})
	}
	require.NoError(t, err)
	require.NoError(t, dpOutput.Close())
	dpWatchdog := time.AfterFunc(10*time.Second, func() { _ = dp.Kill() })
	defer dpWatchdog.Stop()
	dpLine, err := bufio.NewReader(dpReady).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b roster claimed\n", dpLine)

	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	cpArguments := []string{executable, "-test.run=^" + t.Name() + "$", "--", cpMarker}
	cp, err := owner.StartParticipant(
		authority.PublisherV2ControlplaneSlot, executable, cpArguments,
		[3]*os.File{os.Stdin, output, output},
	)
	if cp != nil {
		t.Cleanup(func() {
			_ = cp.Kill()
			_, _ = cp.Wait()
		})
	}
	require.NoError(t, err)
	watchdog := time.AfterFunc(10*time.Second, func() { _ = cp.Kill() })
	defer watchdog.Stop()
	require.NoError(t, output.Close())
	marker, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, done, marker)
	exit, err := cp.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())

	// End the dataplane participant after the control plane is done.
	require.NoError(t, dpInputWrite.Close())
	dpExit, err := dp.Wait()
	require.NoError(t, err)
	require.True(t, dpExit.Success())
}

// Markers of the two acceptance launches. Each check runs its own instance, so
// one closed admission cannot forbid the other check's writes.
const (
	acceptPreparedCPMarker = "l3b-accept-prepared-cp"
	acceptPreparedDPMarker = "l3b-accept-prepared-dp"
	acceptClosedCPMarker   = "l3b-accept-closed-cp"
	acceptClosedDPMarker   = "l3b-accept-closed-dp"

	testRequestKind = 2
)

// publisherV2TestRequest is the canonical request both acceptance checks prove
// the manifest against.
var publisherV2TestRequest = []byte("canonical request bytes")

// Test_InstanceParticipant_AcceptPreparedEntry verifies that a fully prepared
// entry is accepted exactly once on its own instance: the current root is exactly
// its predecessor, the token is the one its own sealed D2 answers with, and the
// root moves from the predecessor to the sealed candidate.
func Test_InstanceParticipant_AcceptPreparedEntry(t *testing.T) {
	profile, receipts, capacity := publisherV2TestLaunch(t)
	switch os.Args[len(os.Args)-1] {
	case acceptPreparedDPMarker:
		runPublisherV2DataplaneChild(t, profile)

		return
	case acceptPreparedCPMarker:
		participant, predecessor, _ := preparePublisherV2Controlplane(
			t, profile, receipts, capacity,
		)
		candidate, index, token := prepareAcceptedEntry(
			t, participant, predecessor, 1, 100,
		)
		rootBefore, ok := participant.AcceptedSnapshotRoot(1)
		require.True(t, ok)
		require.Equal(t, predecessor, rootBefore)
		require.NoError(t, participant.JournalAcceptMutation(
			1, index, 100, publisherV2TestRequest, token, nil,
		))
		rootAfter, ok := participant.AcceptedSnapshotRoot(1)
		require.True(t, ok)
		require.Equal(t, candidate, rootAfter)
		record, err := participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(authority.JournalAccepted), record.Phase)
		require.Equal(t, token, record.Accepted)
		_, err = os.Stdout.WriteString("l3b accept prepared\n")
		require.NoError(t, err)

		return
	}

	runPublisherV2Launch(t, profile, acceptPreparedCPMarker,
		acceptPreparedDPMarker, "l3b accept prepared\n")
}

// Test_InstanceParticipant_StagesModuleConfig verifies that staging binds an
// inactive head to an exact accepted VS and leaves a rejected preflight inert.
func Test_InstanceParticipant_StagesModuleConfig(t *testing.T) {
	const cpMarker = "l3b-stage-module-cp"
	const dpMarker = "l3b-stage-module-dp"
	const done = "l3b module staged\n"
	profile, receipts, capacity := publisherV2TestLaunch(t)
	switch os.Args[len(os.Args)-1] {
	case dpMarker:
		runPublisherV2DataplaneChild(t, profile)
		return
	case cpMarker:
	default:
		runPublisherV2Launch(t, profile, cpMarker, dpMarker, done)
		return
	}
	participant, predecessor, backing := preparePublisherV2Controlplane(t, profile, receipts, capacity)
	require.NoError(t, participant.ClaimVirtualServiceArena(1))
	require.NoError(t, participant.ClaimModuleConfigArena(1))
	const operation = 100
	ranges, _, err := participant.PlanObjectAppends(1, 0, operation, predecessor, 0,
		authority.AcceptedSnapshotBlockA, 1, 1, 0, 8,
		[]authority.ObjectAppend{{Reference: 0, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes}},
	)
	require.NoError(t, err)
	vsIncarnation, err := participant.ReserveObjectIdentity()
	require.NoError(t, err)
	vs, err := participant.AppendVirtualServiceRecord(1, 0, operation, 0,
		authority.VirtualServiceRecord{
			Name: "vs", Incarnation: vsIncarnation,
			Service: authority.AllocationRef{Location: 0x2000, Identity: 0x21},
			Payload: authority.AllocationRef{Location: 0x7000, Identity: 0x71},
		}, ranges[0],
	)
	require.NoError(t, err)
	accepted, index, token := prepareAcceptedEntry(t, participant, predecessor, 1, operation,
		authority.SnapshotRow{Name: "vs", Record: vs},
	)
	require.NoError(t, participant.JournalAcceptMutation(1, index, operation, publisherV2TestRequest, token, nil))
	root, ok := participant.AcceptedSnapshotRoot(1)
	require.True(t, ok)
	require.Equal(t, accepted, root)
	sequence, err := participant.JournalNextIndex(1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), sequence)

	member := &l3bpb.ObjectRef{Name: "vs", Incarnation: binary.BigEndian.AppendUint64(nil, vsIncarnation)}
	config := &l3bpb.ModuleConfig{Name: "mod", Bindings: &l3bpb.BindingList{Members: []*l3bpb.ObjectRef{member}}}
	info, err := backing.Stat()
	require.NoError(t, err)
	readBacking := func() []byte {
		image, err := io.ReadAll(io.NewSectionReader(backing, 0, info.Size()))
		require.NoError(t, err)
		require.Len(t, image, int(info.Size()))
		return image
	}
	before := readBacking()
	wrongVS := authority.AllocationRef{Location: vs.Location, Identity: vs.Identity + 1}
	_, err = participant.StageModuleConfig(1, sequence, root, wrongVS, config)
	require.ErrorIs(t, err, authority.ErrJournalRefused)
	require.True(t, bytes.Equal(before, readBacking()),
		"a pre-OPEN refusal must leave head, intents, cursors and identity high-water unchanged")
	oversized := proto.Clone(config).(*l3bpb.ModuleConfig)
	oversized.Metadata = proto.String("does not fit the local role-5 extent")
	require.NoError(t, oversized.Validate())
	_, err = participant.StageModuleConfig(1, sequence, root, vs, oversized)
	require.ErrorIs(t, err, authority.ErrJournalRefused)
	require.True(t, bytes.Equal(before, readBacking()), "an oversized role-5 record must not open intents")

	staged, err := participant.StageModuleConfig(1, sequence, root, vs, config)
	require.NoError(t, err)
	after := readBacking()
	moduleArena, _, ok := profile.BlockExtent(5)
	require.True(t, ok)
	require.Equal(t, moduleArena+40, staged.Record.Location)
	record := after[staged.Record.Location : staged.Record.Location+312]
	word := binary.NativeEndian.Uint64
	require.Equal(t, staged.Record.Identity, word(record[0:8]))
	require.Equal(t, uint32(0x4d434601), binary.NativeEndian.Uint32(record[8:12]))
	require.Equal(t, uint64(1), word(record[24:32]), "record is SEALED")
	owner := word(record[56:64])
	require.NotZero(t, owner)
	require.Equal(t, vsIncarnation, word(record[288:296]))
	require.Equal(t, vs.Location, word(record[296:304]))
	require.Equal(t, vs.Identity, word(record[304:312]))

	writerArena, _, ok := profile.BlockExtent(authority.PublisherV2WriterBlock)
	require.True(t, ok)
	writerLayout, ok := authority.Block12LayoutOf(capacity)
	require.True(t, ok)
	headOffset := writerArena + writerLayout.TargetHeadsOffset
	require.Equal(t, headOffset, word(record[144:152]))
	head := after[headOffset : headOffset+80]
	require.Equal(t, uint32(0x54484731), binary.NativeEndian.Uint32(head[8:12]))
	require.Equal(t, uint64(1), word(head[32:40]))
	require.Equal(t, word(head[32:40]), word(record[152:160]))
	require.Equal(t, owner, word(head[40:48]))
	require.Equal(t, make([]byte, 32), head[48:80], "head is UNUSED and targetless")
	receiptArena, _, ok := profile.BlockExtent(authority.PublisherV2ReceiptBlock)
	require.True(t, ok)
	receiptLayout, ok := authority.Block11LayoutOf(receipts)
	require.True(t, ok)
	intentOffset := receiptArena + receiptLayout.IntentOffset + sequence*32*72
	intent := after[intentOffset : intentOffset+72]
	require.Equal(t, sequence+1, word(intent[8:16]))
	require.Equal(t, uint64(5), word(intent[32:40]))
	require.Equal(t, uint64(40), word(intent[40:48]))
	require.Equal(t, staged.Record.Location, word(intent[48:56]))
	require.Equal(t, staged.Record.Identity, word(intent[56:64]))
	require.Equal(t, uint64(2), word(intent[64:72]), "record append is DONE")
	rootAfter, ok := participant.AcceptedSnapshotRoot(1)
	require.True(t, ok)
	require.Equal(t, root, rootAfter, "staging does not publish a root")
	_, err = os.Stdout.WriteString(done)
	require.NoError(t, err)
}

// moduleEffectLaunch is the geometry of the module-config effect checks: the
// same canonical receipt and writer blocks, a snapshot block with room for the
// bootstrap, one accepted root and every deliberately bad candidate, and a
// role-5 extent with one staged record per case (each case stages its own, so
// the journal operation can match it) and one target head per stage. No figure
// here is the startup profile.
func moduleEffectLaunch(
	t *testing.T,
) (*authority.InstanceProfile, authority.Block11Capacity, authority.Block12Capacity) {
	t.Helper()
	capacity := authority.Block12Capacity{
		Permits:           8,
		MutationSlots:     13,
		TargetHeads:       13,
		HealthAssignments: 2,
		HealthStreams:     1,
		HealthCheckers:    2,
		HealthOutcomes:    2,
		HealthObligations: 1,
	}
	receipts := authority.Block11Capacity{MutationSlots: 13, EpochRecoveries: 2}
	receiptBytes, ok := authority.Block11Bytes(receipts)
	require.True(t, ok)
	writerBytes, ok := authority.Block12Bytes(capacity)
	require.True(t, ok)
	blocks := make([]uint64, authority.PublisherV2Blocks)
	for index := range blocks {
		blocks[index] = 1024
	}
	blocks[0] = 8192
	blocks[authority.PublisherV2ReceiptBlock] = receiptBytes
	blocks[authority.PublisherV2WriterBlock] = writerBytes
	blocks[authority.PublisherV2ReadyBlock] = authority.PublisherV2RosterBytes(1)
	// One 312-byte staged record per case: the arena header plus twelve
	// records the refusals never publish.
	blocks[5] = 40 + 12*312
	profile, err := authority.NewInstanceProfile(
		29, 2, 1, authority.PublisherV2Blocks, blocks,
	)
	require.NoError(t, err)

	return profile, receipts, capacity
}

// Test_InstanceParticipant_RejectsUnprovedModuleConfigEffect verifies the
// guarded ModuleConfig acceptance boundary on deliberately bad candidates
// only: no positive acceptance runs here.
//
// Every cut is prepared to the compare/exchange — staged record, sealed
// candidate, journal slot, manifest, D1 and D2 — and the refusal itself has to
// change nothing: the complete backing stays as it was after preparation, the
// journal keeps its D1-adopted retention and the accepted root does not move.
// The expiry cut writes the last clock boundary into an isolated grant after
// preparation, with no runtime clock hook and no sleeps. A record that names a
// predecessor the live root has left cannot prove its link there, so the
// acceptance is unavailable rather than a known refusal, and publishes
// nothing. No normal stop is attempted on the
// D1-adopted unaccepted slots: go_journal_drop_all refuses them, so the
// backing is simply retained and discarded with the launch.
func Test_InstanceParticipant_RejectsUnprovedModuleConfigEffect(t *testing.T) {
	const cpMarker = "l3b-module-effect-cp"
	const dpMarker = "l3b-module-effect-dp"
	const done = "l3b module effect refusals\n"
	profile, receipts, capacity := moduleEffectLaunch(t)
	switch os.Args[len(os.Args)-1] {
	case dpMarker:
		runPublisherV2DataplaneChild(t, profile)
		return
	case cpMarker:
	default:
		runPublisherV2Launch(t, profile, cpMarker, dpMarker, done)
		return
	}
	participant, predecessor, backing := preparePublisherV2Controlplane(t, profile, receipts, capacity)
	require.NoError(t, participant.ClaimVirtualServiceArena(1))
	require.NoError(t, participant.ClaimModuleConfigArena(1))

	// One accepted virtual service the link can name.
	const operation = 100
	ranges, _, err := participant.PlanObjectAppends(1, 0, operation, predecessor, 0,
		authority.AcceptedSnapshotBlockA, 1, 1, 0, 8,
		[]authority.ObjectAppend{{Reference: 0, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes}},
	)
	require.NoError(t, err)
	vsIncarnation, err := participant.ReserveObjectIdentity()
	require.NoError(t, err)
	vs, err := participant.AppendVirtualServiceRecord(1, 0, operation, 0,
		authority.VirtualServiceRecord{
			Name: "vs", Incarnation: vsIncarnation,
			Service: authority.AllocationRef{Location: 0x2000, Identity: 0x21},
			Payload: authority.AllocationRef{Location: 0x7000, Identity: 0x71},
		}, ranges[0],
	)
	require.NoError(t, err)
	accepted, index, token := prepareAcceptedEntry(t, participant, predecessor, 1, operation,
		authority.SnapshotRow{Name: "vs", Record: vs},
	)
	require.NoError(t, participant.JournalAcceptMutation(1, index, operation, publisherV2TestRequest, token, nil))
	root, ok := participant.AcceptedSnapshotRoot(1)
	require.True(t, ok)
	require.Equal(t, accepted, root)
	sequence, err := participant.JournalNextIndex(1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), sequence)

	// Every case stages the same canonical body: the exact 26-byte export of
	// cfg->vs in the 32-byte padded region, so the sealed record is 312
	// bytes. Each case stages at its own journal index, exactly as the real
	// create does, so the record's operation is the journal operation that
	// claims it.
	member := &l3bpb.ObjectRef{Name: "vs", Incarnation: binary.BigEndian.AppendUint64(nil, vsIncarnation)}
	config := &l3bpb.ModuleConfig{Name: "cfg", Bindings: &l3bpb.BindingList{Members: []*l3bpb.ObjectRef{member}}}

	// The grants the admissions carry. The instance number is the one the
	// admissions have to repeat, and the absence interval is the pair's own.
	now, err := authority.MonotonicMilliseconds()
	require.NoError(t, err)
	entropy := bytes.Repeat([]byte{0x5a}, authority.PermitEntropyBytes)
	issue := func(kind authority.PermitKind) []byte {
		grant, err := participant.IssuePermit(1, 7, kind, "cfg", 1, 2, now, entropy)
		require.NoError(t, err)

		return grant
	}
	moduleGrant := issue(authority.PermitKindModuleConfig)
	serviceGrant := issue(authority.PermitKindService)
	expiryGrant := issue(authority.PermitKindModuleConfig)

	info, err := backing.Stat()
	require.NoError(t, err)
	image := func() []byte {
		raw, err := io.ReadAll(io.NewSectionReader(backing, 0, info.Size()))
		require.NoError(t, err)

		return raw
	}

	// The live composition the good candidates build on. Each case's candidate
	// is built from the record that case itself staged, so the composition is
	// a builder over the staged record.
	alpha := authority.SnapshotRow{
		Name: "alpha", Record: authority.AllocationRef{Location: 0x2000, Identity: 0x21},
		MemberRevision: 7,
	}
	vsRow := authority.SnapshotRow{Name: "vs", Record: vs}
	base := authority.AcceptedSnapshot{
		Predecessor:            root,
		Services:               []authority.SnapshotRow{alpha},
		VirtualServices:        []authority.SnapshotRow{vsRow},
		ServiceRevision:        2,
		VirtualServiceRevision: 2,
		ModuleConfigRevision:   1,
	}
	withRow := func(
		services []authority.SnapshotRow, serviceRevision uint64,
		record authority.AllocationRef, name string,
	) authority.AcceptedSnapshot {
		composition := base
		composition.Services = services
		composition.ServiceRevision = serviceRevision
		composition.ModuleConfigs = []authority.SnapshotRow{{Name: name, Record: record}}
		composition.ModuleConfigRevision = 2

		return composition
	}
	goodCompose := func(record authority.AllocationRef) authority.AcceptedSnapshot {
		return withRow(base.Services, base.ServiceRevision, record, "cfg")
	}

	// The expiry cut writes the last clock boundary directly into the isolated
	// grant, after that operation was prepared. The grants follow the 40-byte
	// role arena header, the 176-byte writer domain and the 64-byte permit
	// registry, one 176-byte grant per slot, with the expiry word 160 bytes in.
	writerOffset, _, ok := profile.BlockExtent(authority.PublisherV2WriterBlock)
	require.True(t, ok)
	expirySlot := binary.NativeEndian.Uint32(expiryGrant[:4])
	expiryWord := writerOffset + 280 + 176*uint64(expirySlot) + 160
	cutExpiry := func() {
		boundary, err := authority.MonotonicMilliseconds()
		require.NoError(t, err)
		var word [8]byte
		binary.NativeEndian.PutUint64(word[:], boundary)
		_, err = backing.WriteAt(word[:], int64(expiryWord))
		require.NoError(t, err)
	}

	// The participant's own launch incarnation, shared by every journal entry.
	incarnation, err := authority.ParticipantIncarnation()
	require.NoError(t, err)

	// refuse prepares one module-config operation up to the compare/exchange
	// with the given candidate, request and dependency list, and proves the
	// acceptance refuses it without changing anything. A stale case names the
	// bootstrap as the predecessor instead of the live root.
	// The record is staged at the journal slot the case then claims, exactly
	// as the real create does, so the staged record's operation is the journal
	// record's own and every later cut is reached for the reason it names.
	// The admission carries the request's own permit bytes, exactly as the
	// real create passes the same token in both places.
	refuse := func(
		label string,
		compose func(record authority.AllocationRef) authority.AcceptedSnapshot,
		request *l3bpb.CreateModuleConfigRequest,
		dependency []authority.AllocationRef,
		stale bool,
		wrongTarget bool,
		cut func(),
	) {
		normalized, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
		require.NoError(t, err)
		admission := authority.PermitAdmission{
			Instance:     7,
			Kind:         uint64(authority.PermitKindModuleConfig),
			Name:         "cfg",
			Token:        request.GetPermit(),
			AbsenceStart: 1,
			AbsenceEnd:   2,
		}
		predecessorRef := root
		if stale {
			predecessorRef = predecessor
		}
		at, err := participant.JournalNextIndex(1)
		require.NoError(t, err)
		operation := at + 1
		staged, err := participant.StageModuleConfig(1, at, root, vs, config)
		require.NoError(t, err)
		require.Equal(t, uint64(312), staged.RecordBytes)
		target := staged.Record.Identity
		if wrongTarget {
			// A mutually consistent journal/manifest/D1 target that is not the
			// published role-5 row: D2 stays independently correct.
			target ^= 1
		}
		composition := compose(staged.Record)
		composition.Predecessor = predecessorRef
		plan := planSnapshotRows(t, participant, operation, predecessorRef,
			len(composition.Services), len(composition.VirtualServices),
			len(composition.ModuleConfigs))
		candidate, err := participant.SealAcceptedSnapshot(1, operation, composition,
			authority.AcceptedSnapshotBlockA, plan)
		require.NoError(t, err)
		reserved := []authority.AllocationRef{staged.Record}
		require.NoError(t, participant.JournalAppendAt(1, at, authority.JournalRequest{
			Operation:   operation,
			Publisher:   incarnation,
			Epoch:       1,
			RequestKind: authority.PublisherV2RequestKindCreateModuleConfig,
			Target:      target,
			Predecessor: predecessorRef,
			Candidate:   candidate,
			Reserved:    reserved,
			Dependency:  dependency,
		}))
		cell, err := participant.ClaimManifestCell(1, at, operation)
		require.NoError(t, err)
		d1, err := participant.ClaimReceiptCell(1, at, operation, authority.ReceiptD1)
		require.NoError(t, err)
		d2, err := participant.ClaimReceiptCell(1, at, operation, authority.ReceiptD2)
		require.NoError(t, err)
		cohort, err := participant.WorkingCohort(1)
		require.NoError(t, err)
		manifest := authority.OperationManifest{
			Operation:     operation,
			Epoch:         1,
			Publisher:     incarnation,
			RequestKind:   authority.PublisherV2RequestKindCreateModuleConfig,
			Target:        target,
			Predecessor:   predecessorRef,
			Candidate:     candidate,
			Cohort:        cohort,
			RequestDigest: authority.RequestDigest(normalized),
			Reserved:      reserved,
			Dependency:    dependency,
		}
		payload, err := authority.EncodeOperationManifest(manifest)
		require.NoError(t, err)
		require.NoError(t, participant.SealOperationManifest(1, at, operation, cell, manifest))
		require.NoError(t, participant.SealD1Receipt(1, at, operation, d1, cohort, candidate,
			authority.OperationManifestDigest(payload),
			uint32(len(reserved)), uint32(staged.RecordBytes)))
		require.NoError(t, participant.JournalAdoptD1(1, at, operation,
			authority.D1Adoption{Receipt: d1, Cohort: cohort, Index: at}))
		result := authority.MutationToken{Epoch: 1, Identity: staged.Record.Identity}
		require.NoError(t, participant.SealD2Receipt(1, at, operation, d2, result))

		if cut != nil {
			cut()
		}
		before := image()
		err = participant.JournalAcceptMutation(1, at, operation, normalized, result, &admission)
		if stale {
			// The live root has moved past the recorded predecessor, so the
			// acceptance is unproved rather than refused.
			require.ErrorIs(t, err, authority.ErrJournalUnavailable, label)
			require.NotErrorIs(t, err, authority.ErrJournalRefused, label)
		} else {
			require.ErrorIs(t, err, authority.ErrJournalRefused, label)
			require.NotErrorIs(t, err, authority.ErrJournalUnavailable, label)
		}
		require.True(t, bytes.Equal(before, image()),
			label+": the refusal itself changed nothing")
		record, err := participant.JournalRecord(1, at)
		require.NoError(t, err)
		require.Equal(t, uint64(authority.JournalD1Adopted), record.Phase,
			label+": the journal keeps its D1-adopted retention")
		require.Equal(t, authority.MutationToken{}, record.Accepted, label)
		rootNow, ok := participant.AcceptedSnapshotRoot(1)
		require.True(t, ok)
		require.Equal(t, root, rootNow, label+": the accepted root did not move")
	}

	requestOf := func(cfg *l3bpb.ModuleConfig, grant []byte) *l3bpb.CreateModuleConfigRequest {
		return &l3bpb.CreateModuleConfigRequest{Config: cfg, Permit: grant}
	}
	otherLink := proto.Clone(config).(*l3bpb.ModuleConfig)
	otherLink.Bindings = &l3bpb.BindingList{Members: []*l3bpb.ObjectRef{{
		Name:        "vs",
		Incarnation: binary.BigEndian.AppendUint64(nil, vsIncarnation+1),
	}}}
	otherBody := proto.Clone(config).(*l3bpb.ModuleConfig)
	otherBody.Metadata = proto.String("another accepted body")

	// Another requested link: the request names an incarnation the sealed
	// record's link does not carry.
	refuse("another requested link", goodCompose, requestOf(otherLink, moduleGrant),
		[]authority.AllocationRef{vs}, false, false, nil)
	// Another requested body: the request's export is not the record's body.
	refuse("another requested body", goodCompose, requestOf(otherBody, moduleGrant),
		[]authority.AllocationRef{vs}, false, false, nil)
	// Wrong section: the new row sits in the virtual-service segment.
	wrongSectionCompose := func(record authority.AllocationRef) authority.AcceptedSnapshot {
		composition := goodCompose(record)
		composition.VirtualServices = []authority.SnapshotRow{
			{Name: "cfg", Record: record}, vsRow,
		}
		composition.VirtualServiceRevision = 3
		composition.ModuleConfigs = nil
		composition.ModuleConfigRevision = base.ModuleConfigRevision

		return composition
	}
	refuse("row in the wrong section", wrongSectionCompose, requestOf(config, moduleGrant),
		[]authority.AllocationRef{vs}, false, false, nil)
	// Wrong name: the candidate's new row is not the admitted name.
	wrongNameCompose := func(record authority.AllocationRef) authority.AcceptedSnapshot {
		return withRow(base.Services, base.ServiceRevision, record, "cfgx")
	}
	refuse("row of another name", wrongNameCompose, requestOf(config, moduleGrant),
		[]authority.AllocationRef{vs}, false, false, nil)
	// Wrong ref: the new row is not the reserved role-5 record.
	wrongRefCompose := func(authority.AllocationRef) authority.AcceptedSnapshot {
		composition := base
		composition.ModuleConfigs = []authority.SnapshotRow{{
			Name: "cfg", Record: authority.AllocationRef{Location: 0x9000, Identity: 0x91},
		}}
		composition.ModuleConfigRevision = 2

		return composition
	}
	refuse("row of another record", wrongRefCompose, requestOf(config, moduleGrant),
		[]authority.AllocationRef{vs}, false, false, nil)
	// Wrong target: the journal, manifest and D1 name a consistent target that
	// is not the published role-5 row, while the reserved reference, candidate
	// row and independent D2 token stay correct.
	refuse("target of another identity", goodCompose, requestOf(config, moduleGrant),
		[]authority.AllocationRef{vs}, false, true, nil)
	// Wrong dependency: the list names a reference that is not the linked
	// virtual service.
	refuse("dependency of another reference", goodCompose, requestOf(config, moduleGrant),
		[]authority.AllocationRef{{Location: 0x9100, Identity: 0x9101}}, false, false, nil)
	// The candidate altered a prior row.
	alteredRowCompose := func(record authority.AllocationRef) authority.AcceptedSnapshot {
		return withRow([]authority.SnapshotRow{{
			Name: "alpha", Record: authority.AllocationRef{Location: 0x2000, Identity: 0x21},
			MemberRevision: 8,
		}}, base.ServiceRevision, record, "cfg")
	}
	refuse("candidate altered a prior row", alteredRowCompose, requestOf(config, moduleGrant),
		[]authority.AllocationRef{vs}, false, false, nil)
	// The candidate altered a prior revision.
	alteredRevisionCompose := func(record authority.AllocationRef) authority.AcceptedSnapshot {
		return withRow(base.Services, base.ServiceRevision+1, record, "cfg")
	}
	refuse("candidate altered a prior revision", alteredRevisionCompose,
		requestOf(config, moduleGrant), []authority.AllocationRef{vs}, false, false, nil)
	// A stale predecessor: the journal names the bootstrap, which the live
	// root has left, so the link cannot be proved against the predecessor the
	// record names and the acceptance is unavailable without publishing.
	staleCompose := goodCompose
	refuse("stale predecessor", staleCompose, requestOf(config, moduleGrant),
		[]authority.AllocationRef{vs}, true, false, nil)
	// Wrong-kind grant bytes with the correct admission kind: the grant in the
	// registry is of another kind, so the permit check refuses it.
	refuse("grant of another kind", goodCompose, requestOf(config, serviceGrant),
		[]authority.AllocationRef{vs}, false, false, nil)
	// Expiry at the last clock boundary, cut after preparation on an isolated
	// grant.
	refuse("expired grant", goodCompose, requestOf(config, expiryGrant),
		[]authority.AllocationRef{vs}, false, false, cutExpiry)

	_, err = os.Stdout.WriteString(done)
	require.NoError(t, err)
}

// Test_InstanceParticipant_ReadModuleConfigRefusesRowRecordNameMismatch
// verifies that the guarded readback binds the row's name to the sealed
// record's own name.
//
// A root whose module-config row is named "aaa" but points to a valid sealed
// role-5 record named "bbb" can only be published through the generic fixture
// journal: the module-config effect proof itself would refuse it. The reader
// must not attest "aaa" from "bbb"'s record — the mismatch is unavailable,
// never a found attestation and never a clean absence of "aaa".
func Test_InstanceParticipant_ReadModuleConfigRefusesRowRecordNameMismatch(t *testing.T) {
	const cpMarker = "l3b-module-readback-cp"
	const dpMarker = "l3b-module-readback-dp"
	const done = "l3b module readback mismatch\n"
	profile, receipts, capacity := moduleEffectLaunch(t)
	switch os.Args[len(os.Args)-1] {
	case dpMarker:
		runPublisherV2DataplaneChild(t, profile)
		return
	case cpMarker:
	default:
		runPublisherV2Launch(t, profile, cpMarker, dpMarker, done)
		return
	}
	participant, predecessor, _ := preparePublisherV2Controlplane(
		t, profile, receipts, capacity,
	)
	require.NoError(t, participant.ClaimVirtualServiceArena(1))
	require.NoError(t, participant.ClaimModuleConfigArena(1))

	// One accepted virtual service the link can name, exactly as the effect
	// fixture installs it.
	const operation = 100
	ranges, _, err := participant.PlanObjectAppends(1, 0, operation, predecessor, 0,
		authority.AcceptedSnapshotBlockA, 1, 1, 0, 8,
		[]authority.ObjectAppend{{Reference: 0, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes}},
	)
	require.NoError(t, err)
	vsIncarnation, err := participant.ReserveObjectIdentity()
	require.NoError(t, err)
	vs, err := participant.AppendVirtualServiceRecord(1, 0, operation, 0,
		authority.VirtualServiceRecord{
			Name: "vs", Incarnation: vsIncarnation,
			Service: authority.AllocationRef{Location: 0x2000, Identity: 0x21},
			Payload: authority.AllocationRef{Location: 0x7000, Identity: 0x71},
		}, ranges[0],
	)
	require.NoError(t, err)
	accepted, index, token := prepareAcceptedEntry(t, participant, predecessor, 1, operation,
		authority.SnapshotRow{Name: "vs", Record: vs},
	)
	require.NoError(t, participant.JournalAcceptMutation(1, index, operation, publisherV2TestRequest, token, nil))
	root, ok := participant.AcceptedSnapshotRoot(1)
	require.True(t, ok)
	require.Equal(t, accepted, root)
	sequence, err := participant.JournalNextIndex(1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), sequence)

	// Stage a record named "bbb" linked to the accepted "vs": the record
	// itself is a fully valid sealed role-5 record.
	member := &l3bpb.ObjectRef{
		Name:        "vs",
		Incarnation: binary.BigEndian.AppendUint64(nil, vsIncarnation),
	}
	config := &l3bpb.ModuleConfig{
		Name:     "bbb",
		Bindings: &l3bpb.BindingList{Members: []*l3bpb.ObjectRef{member}},
	}
	staged, err := participant.StageModuleConfig(1, sequence, root, vs, config)
	require.NoError(t, err)
	require.Equal(t, uint64(312), staged.RecordBytes)

	// Publish a root whose module-config row is named "aaa" but points to
	// the sealed "bbb" record, through the generic fixture journal.
	readOperation := sequence + 1
	composition := authority.AcceptedSnapshot{
		Predecessor: root,
		Services: []authority.SnapshotRow{{
			Name: "alpha", Record: authority.AllocationRef{Location: 0x2000, Identity: 0x21},
			MemberRevision: 7,
		}},
		VirtualServices:        []authority.SnapshotRow{{Name: "vs", Record: vs}},
		ServiceRevision:        2,
		VirtualServiceRevision: 2,
		ModuleConfigRevision:   2,
		ModuleConfigs:          []authority.SnapshotRow{{Name: "aaa", Record: staged.Record}},
	}
	candidate, err := participant.SealAcceptedSnapshot(1, readOperation, composition,
		authority.AcceptedSnapshotBlockA,
		planSnapshotRows(t, participant, readOperation, root, 1, 1, 1))
	require.NoError(t, err)
	incarnation, err := authority.ParticipantIncarnation()
	require.NoError(t, err)
	mismatchIndex, mismatchToken := prepareFixtureJournalEntry(t, participant, 1,
		readOperation, incarnation, root, candidate, staged.Record.Identity,
		[]authority.AllocationRef{staged.Record}, 0)
	require.NoError(t, participant.JournalAcceptMutation(1, mismatchIndex, readOperation,
		publisherV2TestRequest, mismatchToken, nil))
	mismatchRoot, ok := participant.AcceptedSnapshotRoot(1)
	require.True(t, ok)
	require.Equal(t, candidate, mismatchRoot)

	// The mismatched read is unavailable, never a found attestation of
	// "aaa" and never a clean absence.
	_, found, err := participant.ReadAcceptedModuleConfig(1, "aaa")
	require.ErrorIs(t, err, authority.ErrJournalUnavailable)
	require.False(t, found)
	require.NotErrorIs(t, err, authority.ErrJournalRefused)
	// The record's own name has no row: a proved absence on the resolved
	// snapshot.
	_, found, err = participant.ReadAcceptedModuleConfig(1, "bbb")
	require.NoError(t, err)
	require.False(t, found)

	_, err = os.Stdout.WriteString(done)
	require.NoError(t, err)
}

// Test_InstanceParticipant_AcceptRefusedClosedAdmission verifies that a closed
// admission refuses an otherwise complete entry before the compare/exchange: the
// record is at D1_ADOPTED, its epoch is open, its sealed D2 answers with the token
// and the root is exactly its predecessor, so nothing but the admission can
// refuse. The record, its token and the root must be exactly as they were.
func Test_InstanceParticipant_AcceptRefusedClosedAdmission(t *testing.T) {
	profile, receipts, capacity := publisherV2TestLaunch(t)
	switch os.Args[len(os.Args)-1] {
	case acceptClosedDPMarker:
		runPublisherV2DataplaneChild(t, profile)

		return
	case acceptClosedCPMarker:
		participant, predecessor, _ := preparePublisherV2Controlplane(
			t, profile, receipts, capacity,
		)
		candidate, index, token := prepareAcceptedEntry(
			t, participant, predecessor, 1, 100,
		)
		require.NotEqual(t, predecessor, candidate)
		rootBefore, ok := participant.AcceptedSnapshotRoot(1)
		require.True(t, ok)
		require.Equal(t, predecessor, rootBefore)
		require.NoError(t, participant.CloseWriterAdmission(1))
		require.ErrorIs(t, participant.JournalAcceptMutation(
			1, index, 100, publisherV2TestRequest, token, nil,
		), authority.ErrJournalRefused)
		record, err := participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(authority.JournalD1Adopted), record.Phase)
		require.Equal(t, authority.MutationToken{}, record.Accepted)
		rootAfter, ok := participant.AcceptedSnapshotRoot(1)
		require.True(t, ok)
		require.Equal(t, predecessor, rootAfter)
		_, err = os.Stdout.WriteString("l3b accept closed\n")
		require.NoError(t, err)

		return
	}

	runPublisherV2Launch(t, profile, acceptClosedCPMarker,
		acceptClosedDPMarker, "l3b accept closed\n")
}

// runPublisherV2DataplaneChild claims the working roster of one launch and holds
// it until the parent closes the input.
func runPublisherV2DataplaneChild(t *testing.T, profile *authority.InstanceProfile) {
	t.Helper()
	incarnation, err := authority.ParticipantIncarnation()
	require.NoError(t, err)
	backing, err := authority.ReceiveBacking(3)
	require.NoError(t, err)
	participant, err := authority.AttachParticipant(backing, profile)
	require.NoError(t, err)
	require.NoError(t, backing.Close())
	require.NoError(t, participant.Enter(authority.PublisherV2DataplaneSlot, 1, incarnation))
	require.NoError(t, participant.ClaimPublisherV2Roster(1, 1))
	_, err = os.Stdout.WriteString("l3b roster claimed\n")
	require.NoError(t, err)
	// Hold the claim until the control plane is done.
	_, _ = io.Copy(io.Discard, os.Stdin)
	require.NoError(t, participant.Close())
}

// preparePublisherV2Controlplane attaches the control-plane participant of one
// launch, claims the arenas and admits the writer, and returns the bootstrap root.
func preparePublisherV2Controlplane(
	t *testing.T, profile *authority.InstanceProfile,
	receipts authority.Block11Capacity, capacity authority.Block12Capacity,
) (*authority.InstanceParticipant, authority.AllocationRef, *os.File) {
	t.Helper()
	incarnation, err := authority.ParticipantIncarnation()
	require.NoError(t, err)
	backing, err := authority.ReceiveBacking(3)
	require.NoError(t, err)
	participant, err := authority.AttachParticipant(backing, profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, participant.Close()) })
	t.Cleanup(func() { require.NoError(t, backing.Close()) })
	require.NoError(t, participant.Enter(authority.PublisherV2ControlplaneSlot, 1, incarnation))
	require.NoError(t, participant.PinBlock11Capacity(receipts))
	require.NoError(t, participant.BindWriterDomain(1, capacity))
	require.NoError(t, participant.ClaimReceiptArena(1))
	require.NoError(t, participant.ClaimSnapshotArena(1, authority.AcceptedSnapshotBlockA))
	predecessor, err := participant.BootstrapAcceptedSnapshotRoot(1)
	require.NoError(t, err)
	require.NoError(t, participant.AdmitWriter(1))

	return participant, predecessor, backing
}

// prepareAcceptedEntry prepares one operation up to the compare/exchange.
//
// The candidate is sealed, the journal slot reserved, the manifest and both
// receipt cells claimed while the record is still reserved, and only then the
// manifest, D1 and D2 are sealed and D1 adopted. The returned token is the one D2
// answers with, so the acceptance has nothing left to guess.
func prepareAcceptedEntry(
	t *testing.T, participant *authority.InstanceParticipant,
	predecessor authority.AllocationRef, epoch, operation uint64,
	versions ...authority.SnapshotRow,
) (authority.AllocationRef, uint64, authority.MutationToken) {
	t.Helper()
	incarnation, err := authority.ParticipantIncarnation()
	require.NoError(t, err)
	services := []authority.SnapshotRow{{
		Name:           "alpha",
		Record:         authority.AllocationRef{Location: 0x2000, Identity: 0x21},
		MemberRevision: 7,
	}}
	candidate, err := participant.SealAcceptedSnapshot(epoch, operation,
		authority.AcceptedSnapshot{
			Predecessor:            predecessor,
			Services:               services,
			VirtualServices:        versions,
			ServiceRevision:        2,
			VirtualServiceRevision: 1 + uint64(len(versions)),
			ModuleConfigRevision:   1,
		}, authority.AcceptedSnapshotBlockA,
		planSnapshotRows(t, participant, operation, predecessor, len(services), len(versions), 0))
	require.NoError(t, err)
	reserved := []authority.AllocationRef{
		{Location: 0x7000, Identity: 0x71},
	}
	if len(versions) != 0 {
		reserved = []authority.AllocationRef{versions[0].Record}
	}
	index, token := prepareFixtureJournalEntry(
		t, participant, epoch, operation, incarnation, predecessor, candidate,
		0x21, reserved, 0,
	)

	return candidate, index, token
}

// prepareFixtureJournalEntry seals the existing fixture's receipts before acceptance.
func prepareFixtureJournalEntry(
	t *testing.T, participant *authority.InstanceParticipant, epoch, operation, incarnation uint64,
	predecessor, candidate authority.AllocationRef, target uint64,
	reserved []authority.AllocationRef, recordBytes uint32,
) (uint64, authority.MutationToken) {
	t.Helper()
	index, err := participant.JournalNextIndex(epoch)
	require.NoError(t, err)
	require.NoError(t, participant.JournalAppendAt(epoch, index,
		authority.JournalRequest{
			Operation:   operation,
			Publisher:   incarnation,
			Epoch:       epoch,
			RequestKind: testRequestKind,
			Target:      target,
			Predecessor: predecessor,
			Candidate:   candidate,
			Reserved:    reserved,
		}))
	// Every cell is claimed while the record is still reserved.
	cell, err := participant.ClaimManifestCell(epoch, index, operation)
	require.NoError(t, err)
	d1, err := participant.ClaimReceiptCell(epoch, index, operation, authority.ReceiptD1)
	require.NoError(t, err)
	d2, err := participant.ClaimReceiptCell(epoch, index, operation, authority.ReceiptD2)
	require.NoError(t, err)
	cohort, err := participant.WorkingCohort(epoch)
	require.NoError(t, err)
	manifest := authority.OperationManifest{
		Operation:     operation,
		Epoch:         epoch,
		Publisher:     incarnation,
		RequestKind:   testRequestKind,
		Target:        target,
		Predecessor:   predecessor,
		Candidate:     candidate,
		Cohort:        cohort,
		RequestDigest: authority.RequestDigest(publisherV2TestRequest),
		Reserved:      reserved,
	}
	payload, err := authority.EncodeOperationManifest(manifest)
	require.NoError(t, err)
	require.NoError(t, participant.SealOperationManifest(
		epoch, index, operation, cell, manifest,
	))
	require.NoError(t, participant.SealD1Receipt(
		epoch, index, operation, d1, cohort, candidate,
		authority.OperationManifestDigest(payload),
		uint32(len(reserved)), recordBytes,
	))
	require.NoError(t, participant.JournalAdoptD1(epoch, index, operation,
		authority.D1Adoption{Receipt: d1, Cohort: cohort, Index: index},
	))
	token := authority.MutationToken{Epoch: epoch, Identity: candidate.Identity}
	require.NoError(t, participant.SealD2Receipt(epoch, index, operation, d2, token))

	return index, token
}

// Test_ReadAcceptedServicePolicy_ExactMappedPair verifies that a sealed counters
// record cannot substitute a different policy of the same owner and operation.
func Test_ReadAcceptedServicePolicy_ExactMappedPair(t *testing.T) {
	const readerMarker = "l3b-service-policy-reader"
	const writerMarker = "l3b-service-policy-writer"
	const done = "l3b accepted service policy read\n"
	const epoch, sequence, operation = 1, 0, 1
	profile, receipts, capacity := publisherV2TestLaunch(t)
	switch os.Args[len(os.Args)-1] {
	case readerMarker:
		runPublisherV2DataplaneChild(t, profile)
		return
	case writerMarker:
	default:
		runPublisherV2Launch(t, profile, writerMarker, readerMarker, done)
		return
	}
	participant, predecessor, backing := preparePublisherV2Controlplane(t, profile, receipts, capacity)
	publisher, err := authority.ParticipantIncarnation()
	require.NoError(t, err)
	require.NoError(t, participant.ClaimServiceArena(epoch))
	require.NoError(t, participant.ClaimServicePolicyArena(epoch))
	require.NoError(t, participant.ClaimPolicyCountersArena(epoch))
	cohort, err := participant.WorkingCohort(epoch)
	require.NoError(t, err)
	var dpIncarnation [8]byte
	const rosterIncarnationOffset = 24
	_, err = backing.ReadAt(dpIncarnation[:], int64(cohort.Location)+rosterIncarnationOffset)
	require.NoError(t, err)
	// Only the roster claim is needed for this fixture: there is no started
	// worker or journal assignment to report.
	roster := authority.RosterSnapshot{
		Roster: cohort, Epoch: epoch, Incarnation: binary.NativeEndian.Uint64(dpIncarnation[:]),
		Rows: []authority.PolicyCounterRow{{}},
	}
	frame := []byte{0, 1, 's', 0, 1, 'k', 0, 1, 'r', 1, 0}
	policyBytes, ok := authority.ServicePolicyRecordSize(len(frame))
	require.True(t, ok)
	countersBytes, ok := authority.PolicyCountersRecordSize(len(roster.Rows))
	require.True(t, ok)
	names := []string{"alpha", "bravo"}
	export := [2][]byte{}
	plan := []authority.ObjectAppend{
		{Block: authority.ServicePolicyBlock, Bytes: policyBytes, TailBytes: uint64(len(frame))},
		{Block: authority.ServicePolicyBlock, Bytes: policyBytes, TailBytes: uint64(len(frame))},
		{Block: authority.ServicePolicyBlock, Bytes: policyBytes, TailBytes: uint64(len(frame))},
		{Block: authority.PolicyCountersBlock, Bytes: countersBytes, Rows: 1},
		{Block: authority.PolicyCountersBlock, Bytes: countersBytes, Rows: 1},
	}
	for idx, name := range names {
		export[idx], err = l3bpb.EncodeServiceExport(name, &l3bpb.PolicyBinding{
			Source: []byte("s"), Key: []byte("k"), Revision: []byte("r"),
			Policy: &l3bpb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}},
		})
		require.NoError(t, err)
		serviceBytes, ok := authority.ServiceRecordSize(uint64(len(export[idx])))
		require.True(t, ok)
		plan = append(plan, authority.ObjectAppend{
			Block: authority.ServiceBlock, Bytes: serviceBytes, TailBytes: uint64(len(export[idx])),
		})
	}
	var recordBytes uint32
	for idx := range plan {
		plan[idx].Reference = uint64(idx)
		recordBytes += uint32(plan[idx].Bytes)
	}
	ranges, snapshotPlan, err := participant.PlanObjectAppends(
		epoch, sequence, operation, predecessor, 0, authority.AcceptedSnapshotBlockA,
		len(names), 0, 0, uint64(len(plan)+len(names)+4), plan,
	)
	require.NoError(t, err)
	incarnations := [2]uint64{}
	for idx := range incarnations {
		incarnations[idx], err = participant.ReserveObjectIdentity()
		require.NoError(t, err)
	}
	refs := make([]authority.AllocationRef, len(plan))
	for idx, owner := range []uint64{incarnations[0], incarnations[1], incarnations[1]} {
		refs[idx], err = participant.AppendServicePolicy(epoch, sequence, operation, uint64(idx), owner, frame, ranges[idx])
		require.NoError(t, err)
	}
	rows := make([]authority.SnapshotRow, len(names))
	for idx, name := range names {
		// The second catalogue points to a different sealed policy, but the
		// owner, operation, record geometry and checksum remain valid.
		counterIndex, serviceIndex := 3+idx, 5+idx
		refs[counterIndex], err = participant.AppendPolicyCounters(
			epoch, sequence, operation, uint64(counterIndex), incarnations[idx],
			refs[2*idx], roster, ranges[counterIndex],
		)
		require.NoError(t, err)
		refs[serviceIndex], err = participant.AppendServiceRecord(
			epoch, sequence, operation, uint64(serviceIndex), authority.ServiceRecord{
				Name: name, Incarnation: incarnations[idx], Export: export[idx],
				CompiledPolicy: refs[idx], PolicyCounters: refs[counterIndex],
			}, ranges[serviceIndex],
		)
		require.NoError(t, err)
		rows[idx] = authority.SnapshotRow{Name: name, Record: refs[serviceIndex], MemberRevision: 1}
	}
	candidate, err := participant.SealAcceptedSnapshot(epoch, operation, authority.AcceptedSnapshot{
		Predecessor: predecessor, Services: rows,
		ServiceRevision: 2, VirtualServiceRevision: 1, ModuleConfigRevision: 1,
	}, authority.AcceptedSnapshotBlockA, snapshotPlan)
	require.NoError(t, err)
	index, token := prepareFixtureJournalEntry(
		t, participant, epoch, operation, publisher, predecessor, candidate, refs[5].Identity, refs, recordBytes,
	)
	require.Equal(t, uint64(sequence), index)
	require.NoError(t, participant.JournalAcceptMutation(epoch, index, operation, publisherV2TestRequest, token, nil))
	root, err := participant.ResolveAcceptedSnapshotRoot(epoch)
	require.NoError(t, err)
	require.Equal(t, candidate, root.Ref)
	require.Equal(t, rows, root.Services)

	accepted, found, err := participant.ReadAcceptedServicePolicy(epoch, names[0])
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, authority.AcceptedServicePolicy{
		Incarnation: incarnations[0], Token: authority.MutationToken{Epoch: epoch, Identity: refs[5].Identity},
		Policy: refs[0], Counters: refs[3],
	}, accepted)
	refused, found, err := participant.ReadAcceptedServicePolicy(epoch, names[1])
	require.ErrorIs(t, err, authority.ErrJournalRefused)
	require.False(t, found)
	require.Zero(t, refused)
	absent, found, err := participant.ReadAcceptedServicePolicy(epoch, "absent")
	require.NoError(t, err)
	require.False(t, found)
	require.Zero(t, absent)
	_, err = io.WriteString(os.Stdout, done)
	require.NoError(t, err)
}

// Test_ProveRequestAdmission verifies the acceptance-side decoder: the request
// bytes are read by the sealed request kind itself, and a name or a permit that is
// not the one inside them is refused.
func Test_ProveRequestAdmission(t *testing.T) {
	permit := bytes.Repeat([]byte{0x5a}, authority.PermitTokenBytes)
	serviceBytes, err := proto.Marshal(&l3bpb.CreateServiceRequest{
		Name:   "svc1",
		Permit: permit,
	})
	require.NoError(t, err)
	admission := authority.PermitAdmission{Name: "svc1", Token: permit}
	require.NoError(t, authority.ProveRequestAdmission(
		authority.PublisherV2RequestKindCreateService, serviceBytes, admission,
	))

	wrongName := admission
	wrongName.Name = "svc2"
	require.ErrorIs(t, authority.ProveRequestAdmission(
		authority.PublisherV2RequestKindCreateService, serviceBytes, wrongName,
	), authority.ErrJournalRefused)
	wrongToken := admission
	wrongToken.Token = bytes.Repeat([]byte{0x11}, authority.PermitTokenBytes)
	require.ErrorIs(t, authority.ProveRequestAdmission(
		authority.PublisherV2RequestKindCreateService, serviceBytes, wrongToken,
	), authority.ErrJournalRefused)

	// The virtual service decoder is chosen by the sealed kind, so the same bytes
	// read as another kind are not that request.
	vsBytes, err := proto.Marshal(&l3bpb.CreateVirtualServiceRequest{
		Vs:     &l3bpb.VirtualService{Name: "vs1"},
		Permit: permit,
	})
	require.NoError(t, err)
	require.NoError(t, authority.ProveRequestAdmission(
		authority.PublisherV2RequestKindCreateVirtualService, vsBytes,
		authority.PermitAdmission{Name: "vs1", Token: permit},
	))
	require.ErrorIs(t, authority.ProveRequestAdmission(
		authority.PublisherV2RequestKindCreateService, vsBytes, admission,
	), authority.ErrJournalRefused)
	moduleBytes, err := proto.Marshal(&l3bpb.CreateModuleConfigRequest{
		Config: &l3bpb.ModuleConfig{Name: "mod"},
		Permit: permit,
	})
	require.NoError(t, err)
	require.NoError(t, authority.ProveRequestAdmission(
		authority.PublisherV2RequestKindCreateModuleConfig, moduleBytes,
		authority.PermitAdmission{Name: "mod", Token: permit},
	))
	require.ErrorIs(t, authority.ProveRequestAdmission(
		authority.PublisherV2RequestKindCreateModuleConfig, moduleBytes,
		authority.PermitAdmission{Name: "mod", Token: wrongToken.Token},
	), authority.ErrJournalRefused)
	// An update kind carries no permit, so nothing is admitted for it.
	require.ErrorIs(t, authority.ProveRequestAdmission(2, serviceBytes, admission),
		authority.ErrJournalRefused)
}
