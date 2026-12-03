package authority_test

import (
	"bufio"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// Test_SessionFrontCopy_AddressRoles verifies that the native copy applies
// different address rules to the client, VIP and real.
func Test_SessionFrontCopy_AddressRoles(t *testing.T) {
	for _, tc := range []struct {
		name, client, vip, real string
		want                    bool
	}{
		{"IPv4 copy", "192.0.2.1", "192.0.2.2", "127.0.0.1", true},
		{"mapped client copy", "::ffff:192.0.2.1", "2001:db8::1", "::1", true},
		{"zero prefix real", "192.0.2.1", "192.0.2.2", "0.1.2.3", false},
		{"unspecified IPv6 real", "192.0.2.1", "192.0.2.2", "::", false},
		{"mapped real", "192.0.2.1", "192.0.2.2", "::ffff:192.0.2.3", false},
		{"mapped VIP", "2001:db8::1", "::ffff:192.0.2.2", "::1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var addresses [48]byte
			key := uint64(6) << 50
			for idx, text := range []string{tc.client, tc.vip, tc.real} {
				address := netip.MustParseAddr(text)
				copy(addresses[idx*16:][:16], address.AsSlice())
				if address.Is6() && idx != 0 {
					key |= uint64(1) << (57 + idx)
				}
			}
			require.Equal(t, tc.want, testutils.CopyFrontRow(addresses, key))
		})
	}
}

// Test_SessionFrontRecordBytes verifies that front length includes the session
// rows and the journal of each admitted worker and refuses invalid geometry.
func Test_SessionFrontRecordBytes(t *testing.T) {
	for _, tc := range []struct {
		name           string
		slots, workers uint32
		bytes          uint64
	}{
		{"local front", 16, 1, 1640},
		{"second worker adds one pair and journal", 16, 2, 1776},
		{"missing worker", 16, 0, 0},
		{"non-power-of-two slots", 17, 1, 0},
		{"record length overflow", 1 << 30, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.bytes, authority.SessionFrontRecordBytes(tc.slots, tc.workers))
		})
	}
}

// Test_InstanceParticipant_ObjectArenasSealSuccessor verifies the immutable
// object records on a real mapped writer: block 3 and block 4 are claimed once,
// a payload and a successor version are appended into them, and both can be read
// back only by their exact references.
//
// The geometry is this check's own: the startup profile keeps the bootstrap block
// size for blocks 3 and 4, which cannot hold these records, and the formula is
// reviewed separately. Nothing here claims an S1 capacity.
func Test_InstanceParticipant_ObjectArenasSealSuccessor(t *testing.T) {
	const childMarker = "l3b-object-arena-child"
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
	profile, err := authority.NewInstanceProfile(
		31, 1, 1, authority.PublisherV2Blocks, blocks,
	)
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
		require.NoError(t, participant.BindWriterDomain(1, capacity))
		require.NoError(t, participant.ClaimReceiptArena(1))
		require.NoError(t, participant.ClaimSnapshotArena(1, authority.AcceptedSnapshotBlockA))
		bootstrap, err := participant.BootstrapAcceptedSnapshotRoot(1)
		require.NoError(t, err)
		require.NoError(t, participant.AdmitWriter(1))
		require.NoError(t, participant.ClaimModuleConfigArena(1))
		// A binding outside the accepted root must not take the next slot.
		_, err = participant.StageModuleConfig(1, 0, bootstrap,
			authority.AllocationRef{Location: 0x2000, Identity: 0x21},
			&l3bpb.ModuleConfig{Name: "mod", Bindings: &l3bpb.BindingList{
				Members: []*l3bpb.ObjectRef{{Name: "vs", Incarnation: []byte{0, 0, 0, 0, 0, 0, 0, 1}}},
			}},
		)
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		sequence, err := participant.JournalNextIndex(1)
		require.NoError(t, err)
		require.Zero(t, sequence)

		// Both object arenas are claimed once, by the control plane, and a
		// second claim of either is refused.
		require.NoError(t, participant.ClaimVirtualServiceArena(1))
		require.NoError(t, participant.ClaimVirtualServicePayloadArena(1))
		require.ErrorIs(t, participant.ClaimVirtualServiceArena(1),
			authority.ErrJournalRefused)
		require.ErrorIs(t, participant.ClaimVirtualServicePayloadArena(1),
			authority.ErrJournalRefused)

		candidate, err := participant.SealAcceptedSnapshot(1, 100,
			authority.AcceptedSnapshot{
				Predecessor:            bootstrap,
				Services:               []authority.SnapshotRow{{Name: "alpha", Record: authority.AllocationRef{Location: 0x2000, Identity: 0x21}, MemberRevision: 7}},
				ServiceRevision:        2,
				VirtualServiceRevision: 1,
				ModuleConfigRevision:   1,
			}, authority.AcceptedSnapshotBlockA,
			planSnapshotRows(t, participant, 100, bootstrap, 1, 0, 0))
		require.NoError(t, err)

		rows := []authority.RealStateRow{
			{Incarnation: 0x7001, ConfiguredWeight: 1},
			{Incarnation: 0x7002, ConfiguredWeight: 3, AdminEnabled: true},
		}
		export := []byte{0x0a, 0x03, 'v', 's', '1'}

		// Nothing is appended outside a published reservation: the payload and
		// the record reserve their own cells first.
		_, err = participant.AppendVirtualServicePayload(1, 0, 100, 0,
			candidate, 0x21,
			authority.VirtualServicePayload{
				OwnerIncarnation: incarnation,
				Export:           export,
				Rows:             rows,
			}, authority.ObjectRange{})
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		payloadBytes, ok := authority.VirtualServicePayloadRecordBytes(
			authority.VirtualServicePayloadShape{
				ExportBytes: uint64(len(export)), RealCount: uint64(len(rows)),
			})
		require.True(t, ok)
		// The reservation names the next journal slot; another index is refused.
		_, _, err = participant.PlanObjectAppends(1, 1, 100,
			candidate, 0x21,
			authority.AcceptedSnapshotBlockA, 1, 1, 0, 8,
			[]authority.ObjectAppend{
				{Reference: 0, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes},
			})
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		// A payload step's length has to come from the current accepted snapshot:
		// the snapshot names the service row, the sealed service names its
		// payload, and that sealed payload declares the length. Here the passed
		// snapshot is not the accepted root and the root itself is the bootstrap
		// with no service row, so the chain does not resolve and the plan
		// refuses, writing no cell. That is the bootstrap case: a fresh launch has
		// no predecessor payload to inherit a length from.
		_, _, err = participant.PlanObjectAppends(1, 0, 100,
			candidate, 0x21,
			authority.AcceptedSnapshotBlockA, 1, 1, 0, 8,
			[]authority.ObjectAppend{
				{Reference: 0, Block: authority.VirtualServicePayloadBlock, Bytes: payloadBytes,
					Predecessor: authority.AllocationRef{Location: 0x7100, Identity: 0x7101}},
			})
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		// A plan whose records do not fit the arena publishes nothing. Every step
		// has the valid fixed size, so this is the room check and not the size
		// check: three records fit the 1024-byte block after its header, the
		// fourth does not.
		_, _, err = participant.PlanObjectAppends(1, 0, 100,
			candidate, 0x21,
			authority.AcceptedSnapshotBlockA, 1, 1, 0, 8,
			[]authority.ObjectAppend{
				{Reference: 0, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes},
				{Reference: 1, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes},
				{Reference: 2, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes},
				{Reference: 3, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes},
			})
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		// A plan that names one cell twice is refused before any cell changes.
		_, _, err = participant.PlanObjectAppends(1, 0, 100,
			candidate, 0x21,
			authority.AcceptedSnapshotBlockA, 1, 1, 0, 8,
			[]authority.ObjectAppend{
				{Reference: 0, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes},
				{Reference: 0, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes},
			})
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		// A block-3 step of another length is refused in the proof pass: the
		// arena accepts exactly the fixed record format.
		_, _, err = participant.PlanObjectAppends(1, 0, 100,
			candidate, 0x21,
			authority.AcceptedSnapshotBlockA, 1, 1, 0, 8,
			[]authority.ObjectAppend{
				{Reference: 0, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes + 8},
			})
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		// The exact plan is accepted, which also proves every refused plan above
		// left its cell FREE.
		ranges, _, err := participant.PlanObjectAppends(1, 0, 100,
			candidate, 0x21,
			authority.AcceptedSnapshotBlockA, 1, 1, 0, 8,
			[]authority.ObjectAppend{
				{Reference: 0, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes},
			})
		require.NoError(t, err)
		require.Len(t, ranges, 1)
		require.Less(t, ranges[0].Start, ranges[0].End)

		// The payload record is not written by this plan, so the version names
		// the pair its payload will occupy; the record writer only requires the
		// reference to be nonzero.
		payloadRef := authority.AllocationRef{Location: 0x7100, Identity: 0x7101}

		// A record with the caller's own identity is refused: the arena assigns
		// it, so the caller cannot claim a cell it was not given.
		_, err = participant.AppendVirtualServiceRecord(1, 0, 100, 0,
			authority.VirtualServiceRecord{
				Allocation:  0x7777,
				Operation:   100,
				Incarnation: 0x3001,
				Name:        "vs1",
				Service:     authority.AllocationRef{Location: 0x1000, Identity: 0x2001},
				Payload:     payloadRef,
			}, authority.ObjectRange{})
		require.ErrorIs(t, err, authority.ErrJournalRefused)

		record := authority.VirtualServiceRecord{
			Incarnation:        0x3001,
			Name:               "vs1",
			Service:            authority.AllocationRef{Location: 0x1000, Identity: 0x2001},
			ServiceIncarnation: 0x2001,
			Payload:            payloadRef,
			SessionFront:       authority.AllocationRef{Location: 0x6100, Identity: 0x6101},
			SessionBack:        authority.AllocationRef{Location: 0x6200, Identity: 0x6201},
			Health:             authority.AllocationRef{Location: 0x6300, Identity: 0x6301},
			WLC:                authority.AllocationRef{Location: 0x6400, Identity: 0x6401},
			Counters:           authority.AllocationRef{Location: 0x6500, Identity: 0x6501},
			Cleanup:            authority.AllocationRef{Location: 0x6600, Identity: 0x6601},
			ChainGeneration:    7,
			AcceptedSlots:      3,
		}
		recordRef, err := participant.AppendVirtualServiceRecord(1, 0, 100, 0, record, ranges[0])
		require.NoError(t, err)
		require.NotZero(t, recordRef.Identity)

		// The operation's own journal record names exactly the reserved cells,
		// and it takes the slot the intents named.
		index, err := participant.JournalAppend(1, authority.JournalRequest{
			Operation:   100,
			Publisher:   incarnation,
			Epoch:       1,
			RequestKind: 2,
			Target:      0x21,
			Predecessor: bootstrap,
			Candidate:   candidate,
			Reserved:    []authority.AllocationRef{recordRef},
		})
		require.NoError(t, err)
		require.Equal(t, uint64(0), index)

		// The stored version is the one the caller described, with the identity
		// the arena assigned.
		stored, err := participant.ResolveVirtualServiceRecord(recordRef)
		require.NoError(t, err)
		require.Equal(t, recordRef.Identity, stored.Allocation)
		require.Equal(t, record.Incarnation, stored.Incarnation)
		require.Equal(t, record.Payload, stored.Payload)
		require.Zero(t, stored.Predecessor.Location)
		require.Zero(t, stored.Predecessor.Identity)

		// A reference to another cell, another identity or another record kind
		// is not this record.
		_, err = participant.ResolveVirtualServiceRecord(
			authority.AllocationRef{Location: recordRef.Location, Identity: recordRef.Identity + 1})
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		_, err = participant.ResolveVirtualServiceRecord(
			authority.AllocationRef{Location: recordRef.Location + 296, Identity: recordRef.Identity})
		require.ErrorIs(t, err, authority.ErrJournalRefused)
		_, err = participant.ResolveVirtualServicePayload(recordRef)
		require.ErrorIs(t, err, authority.ErrJournalRefused)

		// The minimal successor: the same incarnation, every runtime reference
		// copied and the exact predecessor. It is appended under its own plan for
		// the next journal slot, so the reservation is the one that names it.
		successor, err := authority.SuccessorVirtualService(stored, recordRef.Location)
		require.NoError(t, err)
		require.Equal(t, stored.Incarnation, successor.Incarnation)
		require.Equal(t, recordRef, successor.Predecessor)
		require.Zero(t, successor.Allocation)
		require.Zero(t, successor.Operation)

		nextRanges, _, err := participant.PlanObjectAppends(1, 1, 101,
			candidate, 0x21,
			authority.AcceptedSnapshotBlockA, 1, 1, 0, 8,
			[]authority.ObjectAppend{
				{Reference: 0, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes},
			})
		require.NoError(t, err)
		nextRef, err := participant.AppendVirtualServiceRecord(1, 1, 101, 0, successor, nextRanges[0])
		require.NoError(t, err)
		require.NotEqual(t, recordRef.Identity, nextRef.Identity)

		next, err := participant.ResolveVirtualServiceRecord(nextRef)
		require.NoError(t, err)
		require.Equal(t, stored.Incarnation, next.Incarnation)
		require.Equal(t, recordRef, next.Predecessor)
		require.Equal(t, successor.Payload, next.Payload)

		_, err = os.Stdout.WriteString("l3b object records sealed\n")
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
	require.Equal(t, "l3b object records sealed\n", marker)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}

// Test_ObjectArenaBytes_MatchTheReviewedMinimum verifies the capacity condition
// against the reviewed fixture: two generations, a 5-byte export and two real
// rows, with the 40-byte arena header.
func Test_ObjectArenaBytes_MatchTheReviewedMinimum(t *testing.T) {
	block3, ok := authority.VirtualServiceArenaBytes(2)
	require.True(t, ok)
	require.Equal(t, uint64(632), block3)

	block4, ok := authority.VirtualServicePayloadArenaBytes(
		[]authority.VirtualServicePayloadShape{
			{ExportBytes: 5, RealCount: 2},
			{ExportBytes: 5, RealCount: 2},
		},
	)
	require.True(t, ok)
	require.Equal(t, uint64(296), block4)

	// The u32 bound is proved before an arena exists, not by the store that
	// would truncate it.
	_, ok = authority.VirtualServiceArenaBytes(1 << 32)
	require.False(t, ok)
	_, ok = authority.VirtualServicePayloadArenaBytes(
		[]authority.VirtualServicePayloadShape{{ExportBytes: 1 << 32}},
	)
	require.False(t, ok)
	_, ok = authority.VirtualServicePayloadArenaBytes(
		[]authority.VirtualServicePayloadShape{
			{ExportBytes: 1 << 30, RealCount: 1 << 28},
		},
	)
	require.False(t, ok)
}
