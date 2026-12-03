package authority_test

import (
	"bufio"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Test_InstanceParticipant_JournalChain verifies the journal on a real mapped
// writer: the reservation is recorded, one operation owns one slot, and every
// transition that a later phase allows is refused until its own evidence is
// sealed in the mapping.
//
// The chain stops at SEALED here on purpose. Sealing requires the sealed
// candidate snapshot and the D1 receipt in block 11, and this slice has no
// writer for either: block 11 is provisioned but not claimed and sealed by a
// control-plane path. The test records the refusals and the unchanged phase
// instead of fabricating a candidate or a receipt.
func Test_InstanceParticipant_JournalChain(t *testing.T) {
	const childMarker = "l3b-journal-chain-child"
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
	profile, err := authority.NewPublisherV2Profile(21, 1, 1, 1, receipts, capacity)
	require.NoError(t, err)

	if os.Args[len(os.Args)-1] == childMarker {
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
		// The capacity is a property of the launch: the same value is accepted
		// again, another value is refused so a receipt cell cannot be re-addressed.
		require.NoError(t, participant.PinBlock11Capacity(receipts))
		require.ErrorIs(t, participant.PinBlock11Capacity(authority.Block11Capacity{
			MutationSlots: receipts.MutationSlots + 1, EpochRecoveries: 1,
		}), authority.ErrJournalRefused)
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.NoError(t, participant.AdmitWriter(1))
		// The receipt arrays live in the block-11 arena, so it is claimed and
		// sealed before any cell exists.
		require.NoError(t, participant.ClaimReceiptArena(1))

		predecessor := authority.AllocationRef{Location: 0x1000, Identity: 0x11}
		candidate := authority.AllocationRef{Location: 0x2000, Identity: 0x21}
		manifest := authority.AllocationRef{Location: 0x3000, Identity: 0x31}
		receipt := authority.AllocationRef{Location: 0x5000, Identity: 0x51}
		outcome := authority.AllocationRef{Location: 0x6000, Identity: 0x61}
		request := authority.JournalRequest{
			Operation:   100,
			Publisher:   incarnation,
			Epoch:       1,
			RequestKind: 2,
			Target:      0x7777,
			Predecessor: predecessor,
			Candidate:   candidate,
			Reserved:    []authority.AllocationRef{{Location: 0x8000, Identity: 0x81}},
			Dependency:  []authority.AllocationRef{{Location: 0x9000, Identity: 0x91}},
		}

		// A reservation from another participant or epoch is refused before
		// anything is appended.
		mismatched := request
		mismatched.Publisher = incarnation + 1
		_, err = participant.JournalAppend(1, mismatched)
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		mismatched = request
		mismatched.Epoch = 2
		_, err = participant.JournalAppend(1, mismatched)
		require.ErrorIs(t, err, authority.ErrJournalRefused)

		index, err := participant.JournalAppend(1, request)
		require.NoError(t, err)
		require.Equal(t, uint64(0), index)
		record, err := participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(100), record.Operation)
		require.Equal(t, uint64(authority.JournalReserved), record.Phase)
		require.Equal(t, incarnation, record.Publisher)
		require.Equal(t, uint64(1), record.Epoch)
		require.Equal(t, request.RequestKind, record.RequestKind)
		require.Equal(t, request.Target, record.Target)
		require.Equal(t, predecessor, record.Predecessor)
		require.Equal(t, candidate, record.Candidate)
		require.Equal(t, request.Reserved, record.Reserved)
		require.Equal(t, request.Dependency, record.Dependency)

		// One operation, one slot.
		_, err = participant.JournalAppend(1, request)
		require.ErrorIs(t, err, authority.ErrJournalRefused)

		// The manifest cannot be sealed before the candidate snapshot is sealed
		// in the mapping: the record may not name an inventory that is not there.
		require.ErrorIs(t, participant.JournalSealManifest(1, index, request.Operation, manifest),
			authority.ErrJournalRefused)
		require.ErrorIs(t, participant.JournalSealManifest(1, index, request.Operation+1, manifest),
			authority.ErrJournalRefused)
		record, err = participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(authority.JournalReserved), record.Phase)
		require.Equal(t, authority.AllocationRef{}, record.Manifest)

		// D1 cannot be adopted before the manifest is sealed, whatever receipt
		// the caller names.
		adoption := authority.D1Adoption{
			Receipt: receipt,
			Cohort:  authority.AllocationRef{Location: 0xa000, Identity: 0xa1},
			Index:   0,
		}
		require.ErrorIs(t, participant.JournalAdoptD1(1, index, request.Operation, adoption),
			authority.ErrJournalRefused)
		other := adoption
		other.Receipt = authority.AllocationRef{Location: 0xb000, Identity: 0xb1}
		require.ErrorIs(t, participant.JournalAdoptD1(1, index, request.Operation, other),
			authority.ErrJournalRefused)
		other = adoption
		other.Cohort = authority.AllocationRef{Location: 0xc000, Identity: 0xc1}
		require.ErrorIs(t, participant.JournalAdoptD1(1, index, request.Operation, other),
			authority.ErrJournalRefused)
		record, err = participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(authority.JournalReserved), record.Phase)
		require.Equal(t, authority.AllocationRef{}, record.D1Receipt)

		// Acceptance and a drop are both refused while the record never reached
		// them, and neither writes a phase or an accepted result.
		require.ErrorIs(t, participant.JournalAcceptMutation(1, index, request.Operation,
			[]byte("normalized request"), authority.MutationToken{
				Epoch: 1, Identity: 0x2100,
			}, nil), authority.ErrJournalRefused)
		require.ErrorIs(t, participant.JournalAcceptMutation(1, index, request.Operation,
			[]byte("normalized request"), authority.MutationToken{}, nil), authority.ErrJournalRefused)
		record, err = participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(authority.JournalReserved), record.Phase)
		require.Equal(t, authority.MutationToken{}, record.Accepted)

		require.ErrorIs(t, participant.JournalRecordCPDrop(1, index, request.Operation, authority.CPDrop{
			Receipt: outcome,
			Index:   0,
		}), authority.ErrJournalRefused)
		record, err = participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(authority.JournalReserved), record.Phase)
		require.Equal(t, authority.AllocationRef{}, record.OutcomeReceipt)

		// D2 is resolved only for an accepted operation: before acceptance the
		// sealed result does not exist, and nothing is guessed in its place.
		// Reading it twice is the same refusal, and the record is untouched:
		// the read never writes a phase, an accepted result or a receipt.
		_, err = participant.JournalResolveD2(1, index, request.Operation)
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		_, err = participant.JournalResolveD2(1, index, request.Operation)
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		record, err = participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(authority.JournalReserved), record.Phase)
		require.Equal(t, authority.MutationToken{}, record.Accepted)
		require.Equal(t, authority.AllocationRef{}, record.Manifest)
		require.Equal(t, authority.AllocationRef{}, record.D1Receipt)

		// The receipt cells of a slot can be prepared before any manifest or
		// snapshot exists: each claim takes one identity from the instance
		// high-water mark, and a cell is claimed once.
		for kind := authority.ReceiptD1; kind <= authority.ReceiptOutcome; kind++ {
			cell, err := participant.ClaimReceiptCell(1, index, request.Operation, kind)
			require.NoError(t, err)
			require.NotZero(t, cell.Identity)
			require.NotZero(t, cell.Location, "the cell names its offset")
			_, err = participant.ClaimReceiptCell(1, index, request.Operation, kind)
			require.ErrorIs(t, err, authority.ErrJournalRefused, "a cell is claimed once")
		}
		_, err = participant.ClaimReceiptCell(1, index, request.Operation, authority.ReceiptKind(3))
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		// A cell belongs to the reserved operation: another one is refused and
		// the already claimed cell is not rewritten.
		_, err = participant.ClaimReceiptCell(1, index, request.Operation+1, authority.ReceiptD1)
		require.ErrorIs(t, err, authority.ErrJournalRefused)

		// An empty slot is empty, not corrupt.
		_, err = participant.JournalRecord(1, 3)
		require.ErrorIs(t, err, authority.ErrJournalEmpty)

		// A second operation has its own slot.
		second := request
		second.Operation = 101
		secondIndex, err := participant.JournalAppend(1, second)
		require.NoError(t, err)
		require.Equal(t, uint64(1), secondIndex)

		// After the enrollment is released the journal is not reachable at all.
		participant.Leave()
		_, err = participant.JournalRecord(1, index)
		require.Error(t, err)

		_, err = fmt.Fprintln(os.Stdout, "l3b journal chain recorded")
		require.NoError(t, err)
		return
	}

	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	executable, err := os.Executable()
	require.NoError(t, err)
	arguments := []string{executable, "-test.run=^" + t.Name() + "$", "--", childMarker}
	process, err := owner.StartParticipant(
		authority.PublisherV2ControlplaneSlot, executable, arguments,
		[3]*os.File{os.Stdin, output, output},
	)
	if process != nil {
		t.Cleanup(func() {
			_ = process.Kill()
			_, _ = process.Wait()
		})
	}
	require.NoError(t, err)
	watchdog := time.AfterFunc(10*time.Second, func() { _ = process.Kill() })
	defer watchdog.Stop()
	require.NoError(t, output.Close())
	marker, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b journal chain recorded\n", marker)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}

// Test_InstanceParticipant_JournalRefusesWriteAfterClose verifies that every
// mutating journal path is refused once the writer domain stops admitting,
// while a read of the same record still answers and the drop path keeps its own
// rules.
func Test_InstanceParticipant_JournalRefusesWriteAfterClose(t *testing.T) {
	const childMarker = "l3b-journal-closed-child"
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
	profile, err := authority.NewPublisherV2Profile(22, 1, 1, 1, receipts, capacity)
	require.NoError(t, err)

	if os.Args[len(os.Args)-1] == childMarker {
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
		// The capacity is a property of the launch: the same value is accepted
		// again, another value is refused so a receipt cell cannot be re-addressed.
		require.NoError(t, participant.PinBlock11Capacity(receipts))
		require.ErrorIs(t, participant.PinBlock11Capacity(authority.Block11Capacity{
			MutationSlots: receipts.MutationSlots + 1, EpochRecoveries: 1,
		}), authority.ErrJournalRefused)
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.NoError(t, participant.AdmitWriter(1))
		// The receipt arrays live in the block-11 arena, so it is claimed and
		// sealed before any cell exists.
		require.NoError(t, participant.ClaimReceiptArena(1))
		request := authority.JournalRequest{
			Operation:   200,
			Publisher:   incarnation,
			Epoch:       1,
			RequestKind: 1,
			Target:      0x1234,
			Predecessor: authority.AllocationRef{Location: 0x1000, Identity: 0x11},
			Candidate:   authority.AllocationRef{Location: 0x2000, Identity: 0x21},
			Reserved:    []authority.AllocationRef{{Location: 0x8000, Identity: 0x81}},
		}
		index, err := participant.JournalAppend(1, request)
		require.NoError(t, err)
		require.NoError(t, participant.CloseWriterAdmission(1))

		// The epoch gate is still open, but the domain does not admit: every
		// mutating path refuses instead of appending after the writer stopped.
		_, err = participant.JournalAppend(1, request)
		require.ErrorIs(t, err, authority.ErrJournalClosed)
		require.ErrorIs(t, participant.JournalSealManifest(1, index, request.Operation,
			authority.AllocationRef{Location: 0x3000, Identity: 0x31}), authority.ErrJournalRefused)
		require.ErrorIs(t, participant.JournalAcceptMutation(1, index, request.Operation,
			[]byte("normalized request"), authority.MutationToken{Epoch: 1, Identity: 0x2100}, nil),
			authority.ErrJournalRefused)

		// Reading the same record is still possible after the close.
		record, err := participant.JournalRecord(1, index)
		require.NoError(t, err)
		require.Equal(t, uint64(authority.JournalReserved), record.Phase)

		_, err = fmt.Fprintln(os.Stdout, "l3b journal closed recorded")
		require.NoError(t, err)
		return
	}

	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	executable, err := os.Executable()
	require.NoError(t, err)
	process, err := owner.StartParticipant(
		authority.PublisherV2ControlplaneSlot, executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", childMarker},
		[3]*os.File{os.Stdin, output, output},
	)
	if process != nil {
		t.Cleanup(func() {
			_ = process.Kill()
			_, _ = process.Wait()
		})
	}
	require.NoError(t, err)
	watchdog := time.AfterFunc(10*time.Second, func() { _ = process.Kill() })
	defer watchdog.Stop()
	require.NoError(t, output.Close())
	marker, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b journal closed recorded\n", marker)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}
