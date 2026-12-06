package authority_test

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// Test_InstanceParticipant_BindsWriterDomain verifies that block 12 is bound to
// the participant's own assignment exactly once, and that the admission the
// backend reports is the shared domain word rather than local state.
func Test_InstanceParticipant_BindsWriterDomain(t *testing.T) {
	const childMarker = "l3b-writer-domain-child"
	capacity := authority.Block12Capacity{
		Permits:           8,
		MutationSlots:     2,
		TargetHeads:       4,
		HealthAssignments: 2,
		HealthStreams:     1,
		HealthCheckers:    2,
		HealthOutcomes:    2,
		HealthObligations: 1,
	}
	receipts := authority.Block11Capacity{MutationSlots: 2, EpochRecoveries: 1}
	profile, err := authority.NewPublisherV2Profile(11, 1, 1, 1, receipts, capacity)
	require.NoError(t, err)

	if os.Args[len(os.Args)-1] == childMarker {
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, backing.Close()) })
		participant, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, participant.Close()) })

		// Binding without an enrolment has no slot to claim.
		require.ErrorContains(t, participant.BindWriterDomain(1, capacity), "requires an enrolled participant")
		require.NoError(t, participant.Enter(0, 1, incarnation))

		// A foreign epoch is not this participant's assignment.
		require.ErrorContains(t, participant.BindWriterDomain(2, capacity), "refused")
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.ErrorContains(t, participant.BindWriterDomain(1, capacity), "refused")

		admitted, err := participant.WriterAdmitted(1)
		require.NoError(t, err)
		require.False(t, admitted)
		require.NoError(t, participant.AdmitWriter(1))
		require.ErrorContains(t, participant.AdmitWriter(1), "already admitting")
		admitted, err = participant.WriterAdmitted(1)
		require.NoError(t, err)
		require.True(t, admitted)
		state, err := participant.WriterDomainState(1)
		require.NoError(t, err)
		require.Equal(t, uint64(1), state)

		require.NoError(t, participant.CloseWriterAdmission(1))
		require.ErrorContains(t, participant.CloseWriterAdmission(1), "already closed")
		admitted, err = participant.WriterAdmitted(1)
		require.NoError(t, err)
		require.False(t, admitted)
		state, err = participant.WriterDomainState(1)
		require.NoError(t, err)
		require.Equal(t, uint64(0), state)

		// The domain was bound for one epoch; another epoch has no domain.
		_, err = participant.WriterAdmitted(2)
		require.ErrorContains(t, err, "not bound for this epoch")

		// The resolver checks the enrolment, so the domain is not reachable
		// after the participant leaves even though the mapping stays attached.
		participant.Leave()
		_, err = participant.WriterAdmitted(1)
		require.ErrorContains(t, err, "not bound for this epoch")
		require.ErrorContains(t, participant.AdmitWriter(1), "not bound for this epoch")
		require.ErrorContains(t, participant.CloseWriterAdmission(1), "not bound for this epoch")

		_, err = fmt.Fprintln(os.Stdout, "l3b writer bound")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
		require.NoError(t, err)
		return
	}

	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	input, release, err := os.Pipe()
	require.NoError(t, err)
	defer input.Close()
	defer release.Close()
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	executable, err := os.Executable()
	require.NoError(t, err)
	arguments := []string{executable, "-test.run=^" + t.Name() + "$", "--", childMarker}
	process, err := owner.StartParticipant(0, executable, arguments, [3]*os.File{input, output, output})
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
	reader := bufio.NewReader(ready)
	marker, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b writer bound\n", marker)
	require.NoError(t, release.Close())
	remaining, err := io.ReadAll(reader)
	require.NoError(t, err)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success(), "%s", remaining)
}

// Test_InstanceParticipant_AdmitRefusesClosedGate verifies that opening admission
// reads the shared gate, while closing the writer's own domain stays possible for a
// normal stop even after the gate was closed.
func Test_InstanceParticipant_AdmitRefusesClosedGate(t *testing.T) {
	const childMarker = "l3b-writer-closed-gate-child"
	capacity := authority.Block12Capacity{
		Permits:           8,
		MutationSlots:     2,
		TargetHeads:       4,
		HealthAssignments: 2,
		HealthStreams:     1,
		HealthCheckers:    2,
		HealthOutcomes:    2,
		HealthObligations: 1,
	}
	receipts := authority.Block11Capacity{MutationSlots: 2, EpochRecoveries: 1}
	profile, err := authority.NewPublisherV2Profile(13, 1, 1, 1, receipts, capacity)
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
		require.NoError(t, participant.Enter(0, 1, incarnation))
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.NoError(t, participant.AdmitWriter(1))
		_, err = fmt.Fprintln(os.Stdout, "l3b writer admitted")
		require.NoError(t, err)
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "closed\n", line)
		// The gate is closed now; the writer still closes its own domain.
		require.NoError(t, participant.CloseWriterAdmission(1))
		state, err := participant.WriterDomainState(1)
		require.NoError(t, err)
		require.Equal(t, uint64(0), state)
		// Reopening would need an open epoch, and the gate is not open.
		require.ErrorContains(t, participant.AdmitWriter(1), "epoch is not open")
		return
	}

	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	input, release, err := os.Pipe()
	require.NoError(t, err)
	defer input.Close()
	defer release.Close()
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	executable, err := os.Executable()
	require.NoError(t, err)
	arguments := []string{executable, "-test.run=^" + t.Name() + "$", "--", childMarker}
	process, err := owner.StartParticipant(0, executable, arguments, [3]*os.File{input, output, output})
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
	require.Equal(t, "l3b writer admitted\n", marker)
	// The child still holds its slot, so the close is not drained; the gate is
	// closed at the exact epoch either way.
	require.False(t, owner.FinishClose(1))
	_, err = io.WriteString(release, "closed\n")
	require.NoError(t, err)
	require.NoError(t, release.Close())
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}

// Test_InstanceParticipant_RejectsForeignSlotWriter verifies that another
// participant of the same epoch cannot read or close the control plane's writer
// domain, even though both are enrolled in the open epoch.
func Test_InstanceParticipant_RejectsForeignSlotWriter(t *testing.T) {
	const ownerMarker = "l3b-writer-owner-child"
	const foreignMarker = "l3b-writer-foreign-child"
	capacity := authority.Block12Capacity{
		Permits:           8,
		MutationSlots:     2,
		TargetHeads:       4,
		HealthAssignments: 2,
		HealthStreams:     1,
		HealthCheckers:    2,
		HealthOutcomes:    2,
		HealthObligations: 1,
	}
	receipts := authority.Block11Capacity{MutationSlots: 2, EpochRecoveries: 1}
	profile, err := authority.NewPublisherV2Profile(12, 2, 1, 1, receipts, capacity)
	require.NoError(t, err)

	switch os.Args[len(os.Args)-1] {
	case ownerMarker:
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, participant.Close()) })
		require.NoError(t, backing.Close())
		require.NoError(t, participant.Enter(0, 1, incarnation))
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		_, err = fmt.Fprintln(os.Stdout, "l3b writer owner bound")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
		require.NoError(t, err)
		return
	case foreignMarker:
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, participant.Close()) })
		require.NoError(t, backing.Close())
		// The dataplane slot enrolls in the same open epoch; only the control
		// plane slot owns block 12.
		require.NoError(t, participant.Enter(1, 1, incarnation))
		_, err = participant.WriterAdmitted(1)
		require.ErrorContains(t, err, "not bound for this epoch and participant")
		require.ErrorContains(t, participant.AdmitWriter(1), "not bound for this epoch and participant")
		require.ErrorContains(t, participant.CloseWriterAdmission(1), "not bound for this epoch and participant")
		_, err = fmt.Fprintln(os.Stdout, "l3b writer foreign refused")
		require.NoError(t, err)
		return
	}

	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	executable, err := os.Executable()
	require.NoError(t, err)

	ownerInput, ownerRelease, err := os.Pipe()
	require.NoError(t, err)
	defer ownerInput.Close()
	defer ownerRelease.Close()
	ownerReady, ownerOutput, err := os.Pipe()
	require.NoError(t, err)
	defer ownerReady.Close()
	defer ownerOutput.Close()
	ownerArguments := []string{executable, "-test.run=^" + t.Name() + "$", "--", ownerMarker}
	ownerProcess, err := owner.StartParticipant(
		0, executable, ownerArguments, [3]*os.File{ownerInput, ownerOutput, ownerOutput},
	)
	if ownerProcess != nil {
		t.Cleanup(func() {
			_ = ownerProcess.Kill()
			_, _ = ownerProcess.Wait()
		})
	}
	require.NoError(t, err)
	defer func() { _ = ownerProcess.Kill() }()
	ownerWatchdog := time.AfterFunc(10*time.Second, func() { _ = ownerProcess.Kill() })
	defer ownerWatchdog.Stop()
	require.NoError(t, ownerOutput.Close())
	marker, err := bufio.NewReader(ownerReady).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b writer owner bound\n", marker)

	foreignInput, foreignRelease, err := os.Pipe()
	require.NoError(t, err)
	defer foreignInput.Close()
	defer foreignRelease.Close()
	foreignReady, foreignOutput, err := os.Pipe()
	require.NoError(t, err)
	defer foreignReady.Close()
	defer foreignOutput.Close()
	foreignArguments := []string{executable, "-test.run=^" + t.Name() + "$", "--", foreignMarker}
	foreignProcess, err := owner.StartParticipant(
		1, executable, foreignArguments, [3]*os.File{foreignInput, foreignOutput, foreignOutput},
	)
	if foreignProcess != nil {
		t.Cleanup(func() {
			_ = foreignProcess.Kill()
			_, _ = foreignProcess.Wait()
		})
	}
	require.NoError(t, err)
	require.NoError(t, foreignOutput.Close())
	foreignWatchdog := time.AfterFunc(10*time.Second, func() { _ = foreignProcess.Kill() })
	defer foreignWatchdog.Stop()
	foreignMarkerLine, err := bufio.NewReader(foreignReady).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b writer foreign refused\n", foreignMarkerLine)
	foreignExit, err := foreignProcess.Wait()
	require.NoError(t, err)
	require.True(t, foreignExit.Success())

	require.NoError(t, ownerRelease.Close())
	ownerExit, err := ownerProcess.Wait()
	require.NoError(t, err)
	require.True(t, ownerExit.Success())
}

// Test_InstanceParticipant_RefusesUnknownAdmissionWord verifies that a word this
// code never writes is reported and never treated as a closed domain or
// overwritten.
func Test_InstanceParticipant_RefusesUnknownAdmissionWord(t *testing.T) {
	const childMarker = "l3b-writer-unknown-word-child"
	capacity := authority.Block12Capacity{
		Permits:           8,
		MutationSlots:     2,
		TargetHeads:       4,
		HealthAssignments: 2,
		HealthStreams:     1,
		HealthCheckers:    2,
		HealthOutcomes:    2,
		HealthObligations: 1,
	}
	receipts := authority.Block11Capacity{MutationSlots: 2, EpochRecoveries: 1}
	profile, err := authority.NewPublisherV2Profile(14, 1, 1, 1, receipts, capacity)
	require.NoError(t, err)

	if os.Args[len(os.Args)-1] == childMarker {
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, participant.Close()) })
		// The descriptor stays open: the exact word is written through a second
		// mapping of the same backing, not through a test hook on the participant.
		t.Cleanup(func() { require.NoError(t, backing.Close()) })
		require.NoError(t, participant.Enter(0, 1, incarnation))
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.NoError(t, participant.AdmitWriter(1))
		require.True(t, testutils.SetWriterDomainAdmission(profile, backing.Fd(), 1, incarnation, 7))

		_, err = participant.WriterAdmitted(1)
		require.ErrorContains(t, err, "unknown admission word 7")
		require.ErrorContains(t, participant.AdmitWriter(1), "unknown admission word 7")
		require.ErrorContains(t, participant.CloseWriterAdmission(1), "unknown admission word 7")
		word, err := participant.WriterDomainState(1)
		require.NoError(t, err)
		require.Equal(t, uint64(7), word, "the unknown word is not rewritten")
		_, err = fmt.Fprintln(os.Stdout, "l3b writer unknown word refused")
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
		0, executable, arguments, [3]*os.File{os.Stdin, output, output},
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
	require.Equal(t, "l3b writer unknown word refused\n", marker)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}

// Test_InstanceParticipant_CloseKeepsUnsettledSlot verifies the order of a
// normal stop: the admission is closed first, the drop is proved second and only
// then is the enrollment released. An appended operation without a CP drop is
// therefore an error that keeps the slot, so the supervisor cannot read the stop
// as orderly and a second attempt does not silently succeed.
func Test_InstanceParticipant_CloseKeepsUnsettledSlot(t *testing.T) {
	const childMarker = "l3b-writer-unsettled-child"
	capacity := authority.Block12Capacity{
		Permits:           8,
		MutationSlots:     2,
		TargetHeads:       4,
		HealthAssignments: 2,
		HealthStreams:     1,
		HealthCheckers:    2,
		HealthOutcomes:    2,
		HealthObligations: 1,
	}
	receipts := authority.Block11Capacity{MutationSlots: 2, EpochRecoveries: 1}
	profile, err := authority.NewPublisherV2Profile(16, 1, 1, 1, receipts, capacity)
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
		require.NoError(t, participant.Enter(0, 1, incarnation))
		// The receipts arena is pinned and claimed first, so the failure below
		// is the unsettled phase and not a missing layout.
		require.NoError(t, participant.PinBlock11Capacity(receipts))
		require.NoError(t, participant.ClaimReceiptArena(1))
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.NoError(t, participant.AdmitWriter(1))
		_, err = participant.JournalAppend(1, authority.JournalRequest{
			Operation:   300,
			Publisher:   incarnation,
			Epoch:       1,
			RequestKind: 1,
			Target:      0x1234,
			Predecessor: authority.AllocationRef{Location: 0x1000, Identity: 0x11},
			Candidate:   authority.AllocationRef{Location: 0x2000, Identity: 0x21},
		})
		require.NoError(t, err)

		// The record never reached an accepted result, so the drop cannot be
		// written: the close reports exactly that uncertainty and keeps the
		// slot, while the admission word is already closed.
		_, err = participant.CloseWriterAdmissionAndLeave(1)
		require.ErrorIs(t, err, authority.ErrJournalUnavailable)
		require.True(t, participant.ParticipantEnrolled(0, 1))
		admitted, err := participant.WriterAdmitted(1)
		require.NoError(t, err)
		require.False(t, admitted, "the admission word is closed with the slot held")
		// A second attempt is still an error, not a silent success over a
		// retained slot.
		_, err = participant.CloseWriterAdmissionAndLeave(1)
		require.Error(t, err)

		_, err = fmt.Fprintln(os.Stdout, "unsettled kept")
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
		0, executable,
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
	line, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "unsettled kept\n", line)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}

// Test_InstanceParticipant_CloseRefusesUnprovedArena verifies that an unclaimed
// receipts arena with a non-empty journal is uncertainty, not a clean refusal: the
// writer may already have accepted something, so the close keeps the slot and does
// not report a state it cannot prove.
func Test_InstanceParticipant_CloseRefusesUnprovedArena(t *testing.T) {
	const childMarker = "l3b-writer-noarena-child"
	capacity := authority.Block12Capacity{
		Permits:           8,
		MutationSlots:     2,
		TargetHeads:       4,
		HealthAssignments: 2,
		HealthStreams:     1,
		HealthCheckers:    2,
		HealthOutcomes:    2,
		HealthObligations: 1,
	}
	receipts := authority.Block11Capacity{MutationSlots: 2, EpochRecoveries: 1}
	profile, err := authority.NewPublisherV2Profile(17, 1, 1, 1, receipts, capacity)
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
		require.NoError(t, participant.Enter(0, 1, incarnation))
		require.NoError(t, participant.PinBlock11Capacity(receipts))
		// The arena stays unclaimed on purpose.
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.NoError(t, participant.AdmitWriter(1))
		_, err = participant.JournalAppend(1, authority.JournalRequest{
			Operation:   400,
			Publisher:   incarnation,
			Epoch:       1,
			RequestKind: 1,
			Target:      0x1234,
			Predecessor: authority.AllocationRef{Location: 0x1000, Identity: 0x11},
			Candidate:   authority.AllocationRef{Location: 0x2000, Identity: 0x21},
		})
		require.NoError(t, err)
		_, err = participant.CloseWriterAdmissionAndLeave(1)
		require.ErrorIs(t, err, authority.ErrJournalUnavailable)
		require.True(t, participant.ParticipantEnrolled(0, 1))

		_, err = fmt.Fprintln(os.Stdout, "unproved arena")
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
		0, executable,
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
	line, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "unproved arena\n", line)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}

// Test_InstanceParticipant_CloseReportsZeroWhileHeld verifies the close contract
// from inside the same lock: the confirmed word is zero and the slot still holds
// the participant at that instant, so the zero is set before the leave rather
// than after it.
func Test_InstanceParticipant_CloseReportsZeroWhileHeld(t *testing.T) {
	const childMarker = "l3b-writer-close-report-child"
	capacity := authority.Block12Capacity{
		Permits:           8,
		MutationSlots:     2,
		TargetHeads:       4,
		HealthAssignments: 2,
		HealthStreams:     1,
		HealthCheckers:    2,
		HealthOutcomes:    2,
		HealthObligations: 1,
	}
	receipts := authority.Block11Capacity{MutationSlots: 2, EpochRecoveries: 1}
	profile, err := authority.NewPublisherV2Profile(15, 1, 1, 1, receipts, capacity)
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
		require.NoError(t, participant.Enter(0, 1, incarnation))
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.NoError(t, participant.AdmitWriter(1))
		report, err := participant.CloseWriterAdmissionAndLeave(1)
		require.NoError(t, err)
		_, err = fmt.Fprintf(os.Stdout, "closed word=%d held=%t\n", report.Word, report.EnrollmentHeld)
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
		0, executable,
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
	line, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "closed word=0 held=true\n", line)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}
