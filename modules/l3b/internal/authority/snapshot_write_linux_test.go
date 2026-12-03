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

// Test_InstanceParticipant_SealsAcceptedSnapshot verifies that a snapshot of
// blocks 0/13 is written on the existing accepted-snapshot form: the arena is
// claimed once, each seal appends one record with three ordered sections, and a
// composition that breaks the documented invariants is refused before anything
// is appended.
func Test_InstanceParticipant_SealsAcceptedSnapshot(t *testing.T) {
	const childMarker = "l3b-snapshot-seal-child"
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
	profile, err := authority.NewPublisherV2Profile(23, 1, 1, 1, receipts, capacity)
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

		// The snapshot arena is claimed once, and a second claim is refused.
		require.NoError(t, participant.ClaimSnapshotArena(1, authority.AcceptedSnapshotBlockA))
		require.ErrorIs(t, participant.ClaimSnapshotArena(1, authority.AcceptedSnapshotBlockA),
			authority.ErrJournalRefused)

		// The bootstrap publishes the initial empty snapshot as the root: it runs
		// before admission opens, and a second call sees the non-zero root.
		initial, err := participant.BootstrapAcceptedSnapshotRoot(1)
		require.NoError(t, err)
		require.NotZero(t, initial.Identity)
		// The installed root is the sealed record, not just a location.
		root, ok := participant.AcceptedSnapshotRoot(1)
		require.True(t, ok)
		require.Equal(t, initial, root)
		_, err = participant.BootstrapAcceptedSnapshotRoot(1)
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		// The same form appended directly is refused now that the root exists.
		_, err = participant.SealAcceptedSnapshot(
			1, 0, authority.EmptyAcceptedSnapshot(),
			authority.AcceptedSnapshotBlockA, authority.SnapshotAppendPlan{},
		)
		require.ErrorIs(t, err, authority.ErrJournalRefused)

		// The writer domain exists but is not admitted yet: a normal snapshot
		// is a write and must be refused before admission opens. The receipt arena
		// is claimed because the reservation is proved through block 11.
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.NoError(t, participant.ClaimReceiptArena(1))

		snapshot := authority.AcceptedSnapshot{
			Predecessor: initial,
			Services: []authority.SnapshotRow{{
				Name:           "alpha",
				Record:         authority.AllocationRef{Location: 0x2000, Identity: 0x21},
				MemberRevision: 7,
			}},
			VirtualServices: []authority.SnapshotRow{{
				Name:   "beta",
				Record: authority.AllocationRef{Location: 0x3000, Identity: 0x31},
			}},
			ModuleConfigs: []authority.SnapshotRow{{
				Name:   "gamma",
				Record: authority.AllocationRef{Location: 0x4000, Identity: 0x41},
			}},
			ServiceRevision:        3,
			VirtualServiceRevision: 5,
			ModuleConfigRevision:   9,
		}
		_, _, err = participant.PlanObjectAppends(
			1, 0, 100, snapshot.Predecessor, 0,
			authority.AcceptedSnapshotBlockA, 1, 1, 1, 8, nil,
		)
		require.ErrorIs(t, err, authority.ErrJournalRefused,
			"planning a snapshot needs the admitting word")
		require.NoError(t, participant.AdmitWriter(1))

		first, err := participant.SealAcceptedSnapshot(
			1, 100, snapshot, authority.AcceptedSnapshotBlockA,
			planSnapshotRange(t, participant, 100, snapshot),
		)
		require.NoError(t, err)
		require.NotZero(t, first.Location)
		require.NotZero(t, first.Identity)

		// A second seal appends a new record: the accepted snapshot is never
		// rewritten in place.
		second, err := participant.SealAcceptedSnapshot(
			1, 101, snapshot, authority.AcceptedSnapshotBlockA,
			planSnapshotRange(t, participant, 101, snapshot),
		)
		require.NoError(t, err)
		require.NotEqual(t, first.Location, second.Location)

		// A composition that breaks the documented invariants is refused before
		// anything is appended.
		bad := snapshot
		bad.Services = []authority.SnapshotRow{{
			Name:   "alpha",
			Record: authority.AllocationRef{Location: 0x2000, Identity: 0x21},
		}}
		_, err = participant.SealAcceptedSnapshot(
			1, 102, bad, authority.AcceptedSnapshotBlockA,
			planSnapshotRange(t, participant, 102, bad),
		)
		require.Error(t, err)

		unsorted := snapshot
		unsorted.Services = []authority.SnapshotRow{
			{
				Name:           "zzz",
				Record:         authority.AllocationRef{Location: 0x2000, Identity: 0x21},
				MemberRevision: 1,
			},
			{
				Name:           "aaa",
				Record:         authority.AllocationRef{Location: 0x2100, Identity: 0x22},
				MemberRevision: 1,
			},
		}
		_, err = participant.SealAcceptedSnapshot(
			1, 103, unsorted, authority.AcceptedSnapshotBlockA,
			planSnapshotRange(t, participant, 103, unsorted),
		)
		require.Error(t, err)

		// A composition that the block cannot hold is refused in C, after the
		// Go checks passed: the cursor does not move either.
		oversized := snapshot
		oversized.Services = make([]authority.SnapshotRow, 0, 300)
		for index := 0; index < 300; index++ {
			oversized.Services = append(oversized.Services, authority.SnapshotRow{
				Name:           fmt.Sprintf("svc%03d", index),
				Record:         authority.AllocationRef{Location: 0x2000, Identity: uint64(index) + 1},
				MemberRevision: 1,
			})
		}
		_, err = participant.SealAcceptedSnapshot(
			1, 104, oversized, authority.AcceptedSnapshotBlockA,
			planSnapshotRange(t, participant, 104, oversized),
		)
		require.ErrorIs(t, err, authority.ErrJournalRefused)

		// A refused composition did not move the arena cursor: the next good
		// record lands exactly one record after the previous one.
		third, err := participant.SealAcceptedSnapshot(
			1, 105, snapshot, authority.AcceptedSnapshotBlockA,
			planSnapshotRange(t, participant, 105, snapshot),
		)
		require.NoError(t, err)
		require.Equal(t, uint64(96+3*104), third.Location-second.Location,
			"a refused seal consumed no room")

		// The snapshot range is reserved by the plan, and the plan is what refuses a
		// composition the arena cannot hold: nothing is written and no cursor moves
		// before the reservation exists.
		index, err := participant.JournalNextIndex(1)
		require.NoError(t, err)
		_, _, err = participant.PlanObjectAppends(
			1, index, 107, snapshot.Predecessor, 0,
			authority.AcceptedSnapshotBlockA, 300, 0, 0, 8, nil,
		)
		require.ErrorIs(t, err, authority.ErrJournalRefused,
			"a composition the arena cannot hold is refused by the plan")

		reserved := planSnapshotRange(t, participant, 108, snapshot)
		require.NotZero(t, reserved)
		_, err = participant.SealAcceptedSnapshot(
			1, 109, snapshot, authority.AcceptedSnapshotBlockA, reserved,
		)
		require.ErrorIs(t, err, authority.ErrJournalRefused,
			"an equal range reserved for a different operation is refused")
		otherPredecessor := snapshot
		otherPredecessor.Predecessor.Identity++
		_, err = participant.SealAcceptedSnapshot(
			1, 108, otherPredecessor, authority.AcceptedSnapshotBlockA, reserved,
		)
		require.ErrorIs(t, err, authority.ErrJournalRefused,
			"an equal range reserved for a different predecessor is refused")
		otherCounts := planSnapshotRows(t, participant, 108, snapshot.Predecessor, 2, 1, 0)
		require.NotZero(t, otherCounts)
		_, err = participant.SealAcceptedSnapshot(
			1, 108, snapshot, authority.AcceptedSnapshotBlockA, otherCounts,
		)
		require.ErrorIs(t, err, authority.ErrJournalRefused,
			"equal total rows do not imply equal section counts")
		fourth, err := participant.SealAcceptedSnapshot(
			1, 108, snapshot, authority.AcceptedSnapshotBlockA, reserved,
		)
		require.NoError(t, err)
		require.Equal(t, uint64(96+3*104), fourth.Location-third.Location,
			"a refused seal consumed no room")
		require.Equal(t, third.Identity+1, fourth.Identity,
			"a refused seal spent no identity")
		_, err = participant.SealAcceptedSnapshot(
			1, 108, snapshot, authority.AcceptedSnapshotBlockA, reserved,
		)
		require.ErrorIs(t, err, authority.ErrJournalRefused,
			"a plan whose range no longer starts at the cursor is refused")

		pending := planSnapshotRange(t, participant, 109, snapshot)
		require.NotZero(t, pending)
		require.NoError(t, participant.JournalAppendAt(1, index, authority.JournalRequest{
			Operation: 108, Publisher: incarnation, Epoch: 1, RequestKind: 9,
			Predecessor: snapshot.Predecessor, Candidate: fourth,
		}))
		_, err = participant.SealAcceptedSnapshot(
			1, 109, snapshot, authority.AcceptedSnapshotBlockA, pending,
		)
		require.ErrorIs(t, err, authority.ErrJournalRefused,
			"advancing the journal invalidates the plan without moving the snapshot cursor")

		// Leave is checked with a plan at the current sequence and cursor.
		pending = planSnapshotRange(t, participant, 109, snapshot)
		require.NotZero(t, pending)
		participant.Leave()
		_, err = participant.SealAcceptedSnapshot(
			1, 109, snapshot, authority.AcceptedSnapshotBlockA, pending,
		)
		require.Error(t, err)

		_, err = fmt.Fprintln(os.Stdout, "l3b accepted snapshot sealed")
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
	require.Equal(t, "l3b accepted snapshot sealed\n", marker)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}

// planSnapshotRange reserves one snapshot with the same plan the creates use and
// answers the range it reserved. A reservation that is refused answers the zero
// range, and the seal then refuses instead of writing an unplanned record.
func planSnapshotRange(
	t *testing.T, participant *authority.InstanceParticipant,
	operation uint64, snapshot authority.AcceptedSnapshot,
) authority.SnapshotAppendPlan {
	t.Helper()
	if operation == 0 {
		return authority.SnapshotAppendPlan{}
	}
	index, err := participant.JournalNextIndex(1)
	if err != nil {
		return authority.SnapshotAppendPlan{}
	}
	_, reserved, err := participant.PlanObjectAppends(
		1, index, operation, snapshot.Predecessor, 0,
		authority.AcceptedSnapshotBlockA,
		len(snapshot.Services), len(snapshot.VirtualServices),
		len(snapshot.ModuleConfigs), 8, nil,
	)
	if err != nil {
		return authority.SnapshotAppendPlan{}
	}

	return reserved
}

// planSnapshotRows is planSnapshotRange for a composition that is built inline:
// the counts are the ones the seal will write.
func planSnapshotRows(
	t *testing.T, participant *authority.InstanceParticipant, operation uint64,
	predecessor authority.AllocationRef, services, versions, configs int,
) authority.SnapshotAppendPlan {
	t.Helper()
	index, err := participant.JournalNextIndex(1)
	if err != nil {
		return authority.SnapshotAppendPlan{}
	}
	_, reserved, err := participant.PlanObjectAppends(
		1, index, operation, predecessor, 0,
		authority.AcceptedSnapshotBlockA, services, versions, configs, 8, nil,
	)
	if err != nil {
		return authority.SnapshotAppendPlan{}
	}

	return reserved
}

// Test_AdvanceAcceptedSnapshot_RefusesExhaustedRevision pins the no-write cut
// the module-config create makes before staging: a list whose revision cannot
// advance refuses the candidate, and a change that touches no list advances
// nothing.
func Test_AdvanceAcceptedSnapshot_RefusesExhaustedRevision(t *testing.T) {
	exhausted := authority.AcceptedSnapshot{
		ServiceRevision:        1,
		VirtualServiceRevision: 1,
		ModuleConfigRevision:   ^uint64(0),
	}
	_, err := authority.AdvanceAcceptedSnapshot(
		exhausted, authority.SnapshotChange{ModuleConfigs: 1},
	)
	require.ErrorContains(t, err, "accepted snapshot revision cannot advance")
	_, err = authority.AdvanceAcceptedSnapshot(
		exhausted, authority.SnapshotChange{},
	)
	require.NoError(t, err)
}
