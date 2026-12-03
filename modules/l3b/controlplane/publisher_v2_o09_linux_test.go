package l3b_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// Test_UpdateRealServerState_NameValidationOrder verifies that a direct update
// checks targets first and refuses a bad name before encoding or lookup.
func Test_UpdateRealServerState_NameValidationOrder(t *testing.T) {
	owner, _, _ := o09AuthorityFixture(t)
	if owner == nil {
		return
	}
	// The zero version identity would fail canonical encoding if it were reached.
	token := binary.BigEndian.AppendUint64(nil, 1)
	token = binary.BigEndian.AppendUint64(token, 0)
	for _, tc := range []struct {
		name   string
		target *l3bpb.SetState
		want   string
	}{
		{"invalid target precedes invalid name", &l3bpb.SetState{}, "a target has no real"},
		{"valid target reaches name check before encoding", &l3bpb.SetState{
			Real: &l3bpb.RealRef{
				Key:         &l3bpb.RealKey{DestinationAddress: ipv4(1)},
				Incarnation: binary.BigEndian.AppendUint64(nil, 1),
			},
			Enabled: proto.Bool(true),
		}, "name must be at most 79 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := owner.UpdateRealServerState(&l3bpb.UpdateRealServerStateRequest{
				Name: strings.Repeat("a", 80), ExpectedToken: token, Targets: []*l3bpb.SetState{tc.target},
			})
			require.EqualError(t, err, tc.want)
			require.Zero(t, result)
		})
	}
}

// Test_UpdateRealServerState_UnprovedFront verifies that target errors and a no-op
// precede front proof, and that no request changes the mapped backing.
func Test_UpdateRealServerState_UnprovedFront(t *testing.T) {
	const epoch = 1
	owner, participant, backing := o09AuthorityFixture(t)
	if owner == nil {
		return
	}
	incarnation, err := authority.ParticipantIncarnation()
	require.NoError(t, err)
	predecessor, ok := participant.AcceptedSnapshotRoot(epoch)
	require.True(t, ok)
	real := testReals(0x11)[0]
	root, version := acceptUnprovedFrontFixture(t, participant, incarnation, predecessor, real)
	require.ErrorIs(t, participant.ProveSessionFront(epoch, version, authority.AllocationRef{}), authority.ErrJournalRefused)
	copyWithoutFront, err := participant.ReadLocalSessionFront(epoch, version, authority.AllocationRef{})
	require.ErrorIs(t, err, authority.ErrJournalRefused)
	require.Zero(t, copyWithoutFront)
	currentToken := authority.MutationToken{Epoch: epoch, Identity: version.Identity}
	tokenBytes := binary.BigEndian.AppendUint64(nil, currentToken.Epoch)
	tokenBytes = binary.BigEndian.AppendUint64(tokenBytes, currentToken.Identity)
	info, err := backing.Stat()
	require.NoError(t, err)
	readBacking := func(t *testing.T) []byte {
		t.Helper()
		image, err := io.ReadAll(io.NewSectionReader(backing, 0, info.Size()))
		require.NoError(t, err)
		require.Len(t, image, int(info.Size()))
		return image
	}
	t.Run("accepted VS and parent can be read without a FRONT", func(t *testing.T) {
		snapshot, err := participant.ResolveAcceptedSnapshotRoot(epoch)
		require.NoError(t, err)
		require.Len(t, snapshot.Services, 1)
		parentReference := snapshot.Services[0].Record
		parent, err := participant.ResolveServiceRecord(parentReference)
		require.NoError(t, err)
		virtualService, err := participant.ResolveVirtualServiceRecord(version)
		require.NoError(t, err)
		before := readBacking(t)
		result, err := owner.ReadAcceptedVirtualService(t.Context(), "vs1")
		require.NoError(t, err)
		require.Equal(t, l3b.AcceptedVirtualService{
			Incarnation:       virtualService.Incarnation,
			Token:             currentToken,
			ParentName:        "svc",
			ParentIncarnation: parent.Incarnation,
			ParentToken:       authority.MutationToken{Epoch: epoch, Identity: parentReference.Identity},
		}, result)
		absent, err := owner.ReadAcceptedVirtualService(t.Context(), "absent")
		require.Equal(t, codes.NotFound, status.Code(err))
		require.Zero(t, absent)
		require.True(t, bytes.Equal(before, readBacking(t)), "the complete backing must be unchanged")
	})
	for _, tc := range []struct {
		name        string
		address     []byte
		incarnation uint64
		enabled     bool
		wantError   error
	}{
		{"missing key returns NotFound before front proof", ipv4(9), real.incarnation, false, l3b.ErrPublisherV2KeyNotFound},
		{"stale real returns Aborted before front proof", real.address, real.incarnation + 1, false, l3b.ErrPublisherV2IncarnationStale},
		{"equal update returns current token without front proof", real.address, real.incarnation, true, nil},
		{"changing update refuses the unproved front", real.address, real.incarnation, false, authority.ErrJournalRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := readBacking(t)
			result, err := owner.UpdateRealServerState(&l3bpb.UpdateRealServerStateRequest{
				Name: "vs1", ExpectedToken: tokenBytes,
				Targets: []*l3bpb.SetState{{
					Real: &l3bpb.RealRef{
						Key:         &l3bpb.RealKey{DestinationAddress: tc.address},
						Incarnation: binary.BigEndian.AppendUint64(nil, tc.incarnation),
					},
					Enabled: proto.Bool(tc.enabled),
				}},
			})
			require.True(t, bytes.Equal(before, readBacking(t)), "the complete backing must be unchanged")
			rootAfter, ok := participant.AcceptedSnapshotRoot(epoch)
			require.True(t, ok)
			require.Equal(t, root, rootAfter)
			if tc.wantError != nil {
				require.ErrorIs(t, err, tc.wantError)
				require.Zero(t, result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, currentToken, result)
		})
	}
}

// o09AuthorityFixture holds a ready reader and initializes the writer through
// the same one-shot attachment path as the launch bootstrap.
func o09AuthorityFixture(t *testing.T) (*l3b.PublisherV2Authority, *authority.InstanceParticipant, *os.File) {
	t.Helper()
	const epoch = 1
	const readerMarker = "o09-front-reader"
	const writerMarker = "o09-front-writer"
	receipts := authority.Block11Capacity{MutationSlots: 4, EpochRecoveries: 1}
	capacity := authority.Block12Capacity{Permits: 3, MutationSlots: 4, TargetHeads: 1}
	profile, err := authority.NewPublisherV2Profile(29, 2, 6, 1, receipts, capacity)
	require.NoError(t, err)
	marker := os.Args[len(os.Args)-1]
	if marker != readerMarker && marker != writerMarker {
		runUnprovedFrontCohort(t, profile, readerMarker, writerMarker)
		return nil, nil, nil
	}
	backing, err := authority.ReceiveBacking(3)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backing.Close()) })
	participant, err := authority.AttachParticipant(backing, profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, participant.Close()) })
	incarnation, err := authority.ParticipantIncarnation()
	require.NoError(t, err)
	if marker == readerMarker {
		require.NoError(t, participant.Enter(authority.PublisherV2DataplaneSlot, epoch, incarnation))
		require.True(t, testutils.MarkPublisherV2Ready(participant, profile, backing.Fd(), epoch, incarnation, 1))
		_, err = io.WriteString(os.Stdout, "roster claimed\n")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, os.Stdin)
		require.NoError(t, err)
		return nil, nil, nil
	}
	instance, digest, err := profile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	geometry, ok := authority.Block12LayoutOf(capacity)
	require.True(t, ok)
	cfg := &l3b.Config{PublisherV2: &l3b.PublisherV2Assignment{
		ExpectedInstance: instance, ExpectedWorkers: 1,
		ProfileDigest:  hex.EncodeToString(digest[:]),
		PermitCapacity: uint32(capacity.Permits), MutationSlots: uint32(capacity.MutationSlots),
		ModuleTargetHeads: uint32(capacity.TargetHeads),
	}}
	backend, err := l3b.NewPublisherBackendV2Fresh(&l3b.PublisherV2Start{Epoch: epoch}, cfg, profile, geometry)
	require.NoError(t, err)
	live, err := backend.AttachAuthority(participant, receipts, incarnation)
	require.NoError(t, err)
	again, err := backend.AttachAuthority(participant, receipts, incarnation)
	require.ErrorContains(t, err, "already bound")
	require.Nil(t, again)
	require.True(t, live.Admitted())
	return live, participant, backing
}

// Test_BindRealTargets_RefusesMismatchedTargetLengths verifies that incomplete
// parallel target arrays cannot panic or change the native rows.
func Test_BindRealTargets_RefusesMismatchedTargetLengths(t *testing.T) {
	for _, tc := range []struct {
		name         string
		incarnations []uint64
		enabled      []bool
	}{
		{"missing incarnation", nil, []bool{false}},
		{"missing state", []uint64{0x11}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reals := testReals(0x11)
			rows := testRows(reals...)
			before := append([]authority.RealStateRow(nil), rows...)
			changed, rewritten, err := l3b.BindRealTargets(
				testExport(t, 1, reals...), rows,
				[]string{"4/0a000001/-"}, tc.incarnations, tc.enabled,
			)
			require.ErrorContains(t, err, "equal lengths")
			require.Zero(t, changed)
			require.Nil(t, rewritten)
			require.Equal(t, before, rows)
		})
	}
}

// runUnprovedFrontCohort holds a reader's roster through the writer's checks.
func runUnprovedFrontCohort(t *testing.T, profile *authority.InstanceProfile, readerMarker, writerMarker string) {
	t.Helper()
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	executable, err := os.Executable()
	require.NoError(t, err)
	input, release, err := os.Pipe()
	require.NoError(t, err)
	defer input.Close()
	defer release.Close()
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	start := func(slot int, marker string, stdio [3]*os.File) *os.Process {
		process, err := owner.StartParticipant(slot, executable,
			[]string{executable, "-test.run=^" + t.Name() + "$", "--", marker}, stdio,
		)
		if process != nil {
			t.Cleanup(func() { _ = process.Kill(); _, _ = process.Wait() })
		}
		require.NoError(t, err)
		return process
	}
	reader := start(int(authority.PublisherV2DataplaneSlot), readerMarker, [3]*os.File{input, output, output})
	readerDeadline := time.AfterFunc(20*time.Second, func() { _ = reader.Kill() })
	defer readerDeadline.Stop()
	require.NoError(t, output.Close())
	line, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "roster claimed\n", line)
	writerOutput, err := os.CreateTemp(t.TempDir(), "writer-output")
	require.NoError(t, err)
	defer writerOutput.Close()
	writer := start(int(authority.PublisherV2ControlplaneSlot), writerMarker,
		[3]*os.File{os.Stdin, writerOutput, writerOutput},
	)
	writerDeadline := time.AfterFunc(10*time.Second, func() { _ = writer.Kill() })
	defer writerDeadline.Stop()
	status, err := writer.Wait()
	require.NoError(t, err)
	diagnostics, err := os.ReadFile(writerOutput.Name())
	require.NoError(t, err)
	require.True(t, status.Success(), "%s", diagnostics)
	require.NoError(t, release.Close())
	status, err = reader.Wait()
	require.NoError(t, err)
	require.True(t, status.Success())
}

// acceptUnprovedFrontFixture installs one sealed VS and payload through the
// fixture journal, leaving the front absent in the accepted version.
func acceptUnprovedFrontFixture(
	t *testing.T, participant *authority.InstanceParticipant, publisher uint64,
	predecessor authority.AllocationRef, real testReal,
) (authority.AllocationRef, authority.AllocationRef) {
	t.Helper()
	const epoch, sequence, operation = 1, 0, 1
	const slots = 16
	serviceExport, err := l3bpb.EncodeServiceExport("svc", &l3bpb.PolicyBinding{
		Source: []byte("s"), Key: []byte("k"), Revision: []byte("r"),
		Policy: &l3bpb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}},
	})
	require.NoError(t, err)
	serviceBytes, ok := authority.ServiceRecordSize(uint64(len(serviceExport)))
	require.True(t, ok)
	export := testExport(t, slots, real)
	rows := testRows(real)
	payloadBytes, ok := authority.VirtualServicePayloadRecordBytes(authority.VirtualServicePayloadShape{
		ExportBytes: uint64(len(export)), RealCount: uint64(len(rows)),
	})
	require.True(t, ok)
	ranges, snapshotPlan, err := participant.PlanObjectAppends(
		epoch, sequence, operation, predecessor, 0, authority.AcceptedSnapshotBlockA, 1, 1, 0, 9,
		[]authority.ObjectAppend{
			{Reference: 0, Block: authority.ServiceBlock, Bytes: serviceBytes, TailBytes: uint64(len(serviceExport))},
			{Reference: 1, Block: authority.VirtualServicePayloadBlock, Bytes: payloadBytes, TailBytes: uint64(len(export)), Rows: uint64(len(rows))},
			{Reference: 2, Block: authority.VirtualServiceBlock, Bytes: authority.VirtualServiceRecordBytes},
		},
	)
	require.NoError(t, err)
	serviceIncarnation, err := participant.ReserveObjectIdentity()
	require.NoError(t, err)
	service, err := participant.AppendServiceRecord(epoch, sequence, operation, 0,
		authority.ServiceRecord{Name: "svc", Incarnation: serviceIncarnation, Export: serviceExport}, ranges[0],
	)
	require.NoError(t, err)
	payload, err := participant.AppendVirtualServicePayload(epoch, sequence, operation, 1, predecessor, 0,
		authority.VirtualServicePayload{OwnerIncarnation: publisher, Export: export, Rows: rows}, ranges[1],
	)
	require.NoError(t, err)
	versionIncarnation, err := participant.ReserveObjectIdentity()
	require.NoError(t, err)
	version, err := participant.AppendVirtualServiceRecord(epoch, sequence, operation, 2,
		authority.VirtualServiceRecord{
			Name: "vs1", Incarnation: versionIncarnation, Service: service, ServiceIncarnation: serviceIncarnation,
			Payload: payload, ChainGeneration: 1, AcceptedSlots: slots,
		}, ranges[2],
	)
	require.NoError(t, err)
	root, err := participant.SealAcceptedSnapshot(epoch, operation, authority.AcceptedSnapshot{
		Predecessor:            predecessor,
		ServiceRevision:        2,
		VirtualServiceRevision: 2,
		ModuleConfigRevision:   1,
		Services:               []authority.SnapshotRow{{Name: "svc", Record: service, MemberRevision: 1}},
		VirtualServices:        []authority.SnapshotRow{{Name: "vs1", Record: version}},
	}, authority.AcceptedSnapshotBlockA, snapshotPlan)
	require.NoError(t, err)
	request := []byte("o09 front fixture")
	reserved := []authority.AllocationRef{service, payload, version}
	require.NoError(t, participant.JournalAppendAt(epoch, sequence, authority.JournalRequest{
		Operation: operation, Publisher: publisher, Epoch: epoch, RequestKind: l3b.PublisherV2RequestKindUpdateRealServerState,
		Target: version.Identity, Predecessor: predecessor, Candidate: root, Reserved: reserved,
	}))
	manifestCell, err := participant.ClaimManifestCell(epoch, sequence, operation)
	require.NoError(t, err)
	d1, err := participant.ClaimReceiptCell(epoch, sequence, operation, authority.ReceiptD1)
	require.NoError(t, err)
	d2, err := participant.ClaimReceiptCell(epoch, sequence, operation, authority.ReceiptD2)
	require.NoError(t, err)
	cohort, err := participant.WorkingCohort(epoch)
	require.NoError(t, err)
	manifest := authority.OperationManifest{
		Operation: operation, Publisher: publisher, Epoch: epoch, RequestKind: l3b.PublisherV2RequestKindUpdateRealServerState,
		Target: version.Identity, Predecessor: predecessor, Candidate: root, Reserved: reserved,
		Cohort: cohort, RequestDigest: authority.RequestDigest(request),
	}
	encoded, err := authority.EncodeOperationManifest(manifest)
	require.NoError(t, err)
	require.NoError(t, participant.SealOperationManifest(epoch, sequence, operation, manifestCell, manifest))
	require.NoError(t, participant.SealD1Receipt(epoch, sequence, operation, d1, cohort, root,
		authority.OperationManifestDigest(encoded), uint32(len(reserved)),
		uint32(serviceBytes+payloadBytes+authority.VirtualServiceRecordBytes),
	))
	require.NoError(t, participant.JournalAdoptD1(epoch, sequence, operation,
		authority.D1Adoption{Receipt: d1, Cohort: cohort, Index: sequence},
	))
	accepted := authority.MutationToken{Epoch: epoch, Identity: version.Identity}
	require.NoError(t, participant.SealD2Receipt(epoch, sequence, operation, d2, accepted))
	require.NoError(t, participant.JournalAcceptMutation(epoch, sequence, operation, request, accepted, nil))
	return root, version
}

// testReal is one authored real of a test export: its destination, the
// incarnation the diagnostic states and the row values the diagnostic carries.
type testReal struct {
	address     []byte
	incarnation uint64
	weight      uint32
	admin       bool
}

func ipv4(last byte) []byte {
	return []byte{10, 0, 0, last}
}

// testExport writes the sealed export body of one version with the same codec the
// production writer uses.
func testExport(t *testing.T, slots uint32, reals ...testReal) []byte {
	t.Helper()
	descriptor := &l3bpb.VirtualService{
		Name:  "vs1",
		Reals: &l3bpb.RealList{},
	}
	states := make([]l3bpb.AcceptedRealState, 0, len(reals))
	for _, real := range reals {
		key := &l3bpb.RealKey{DestinationAddress: real.address}
		descriptor.Reals.Members = append(descriptor.Reals.Members, &l3bpb.Real{Key: key})
		enabled := real.admin
		states = append(states, l3bpb.AcceptedRealState{
			Real: &l3bpb.RealRef{
				Key:         &l3bpb.RealKey{DestinationAddress: real.address},
				Incarnation: binary.BigEndian.AppendUint64(nil, real.incarnation),
			},
			ConfiguredWeight: real.weight,
			AdminEnabled:     &enabled,
		})
	}
	raw, err := l3bpb.EncodeVirtualServiceExport(descriptor, slots, states)
	require.NoError(t, err)

	return raw
}

func testRows(reals ...testReal) []authority.RealStateRow {
	rows := make([]authority.RealStateRow, 0, len(reals))
	for _, real := range reals {
		rows = append(rows, authority.RealStateRow{
			Incarnation:      real.incarnation,
			ConfiguredWeight: real.weight,
			AdminEnabled:     real.admin,
		})
	}

	return rows
}

func testReals(incarnations ...uint64) []testReal {
	reals := make([]testReal, 0, len(incarnations))
	for index, incarnation := range incarnations {
		reals = append(reals, testReal{
			address:     ipv4(byte(index + 1)),
			incarnation: incarnation,
			weight:      uint32(index + 1),
			admin:       true,
		})
	}

	return reals
}

// Test_BindRealTargets_FindsByKeyAndProvesTheRow verifies that a target is applied
// to the row its F03 key names, not to the row its authored position happens to
// point at: the request lists two reals in the opposite order to the export. The
// answer is the same body re-encoded, with the descriptor and slot count kept.
func Test_BindRealTargets_FindsByKeyAndProvesTheRow(t *testing.T) {
	reals := testReals(0x11, 0x12, 0x13)
	export := testExport(t, 1000, reals...)
	rows := testRows(reals...)
	keys := []string{
		"4/0a000003/-",
		"4/0a000001/-",
	}
	changed, rewritten, err := l3b.BindRealTargets(
		export, rows, keys, []uint64{0x13, 0x11}, []bool{false, true},
	)
	require.NoError(t, err)
	require.Equal(t, 1, changed)
	require.True(t, rows[0].AdminEnabled)
	require.True(t, rows[1].AdminEnabled)
	require.False(t, rows[2].AdminEnabled)

	descriptor, slots, states, err := l3bpb.DecodeVirtualServiceExport(rewritten)
	require.NoError(t, err)
	require.Equal(t, uint32(1000), slots)
	members := descriptor.GetReals().GetMembers()
	require.Len(t, members, 3)
	for index, member := range members {
		require.Equal(t, reals[index].address, member.GetKey().GetDestinationAddress())
	}
	byKey := make(map[string]l3bpb.AcceptedRealState, len(states))
	for _, state := range states {
		key := fmt.Sprintf("4/%x/-", state.Real.GetKey().GetDestinationAddress())
		byKey[key] = state
	}
	require.Len(t, byKey, 3)
	third, ok := byKey["4/0a000003/-"]
	require.True(t, ok)
	require.NotNil(t, third.AdminEnabled)
	require.False(t, *third.AdminEnabled)
	first, ok := byKey["4/0a000001/-"]
	require.True(t, ok)
	require.NotNil(t, first.AdminEnabled)
	require.True(t, *first.AdminEnabled)
}

// Test_BindRealTargets_RefusesAnAbsentKey verifies that a key the sealed version
// does not have changes nothing, even when the same position holds a known
// incarnation.
func Test_BindRealTargets_RefusesAnAbsentKey(t *testing.T) {
	reals := testReals(0x11, 0x12)
	export := testExport(t, 1, reals...)
	rows := testRows(reals...)
	changed, rewritten, err := l3b.BindRealTargets(
		export, rows, []string{"4/0a000009/-"}, []uint64{0x11}, []bool{false},
	)
	require.ErrorIs(t, err, l3b.ErrPublisherV2KeyNotFound)
	require.Zero(t, changed)
	require.Nil(t, rewritten)
	require.True(t, rows[0].AdminEnabled)
	require.True(t, rows[1].AdminEnabled)
}

// Test_BindRealTargets_RefusesAStaleIncarnation verifies that a key present at
// another incarnation is a precondition failure, not a change.
func Test_BindRealTargets_RefusesAStaleIncarnation(t *testing.T) {
	reals := testReals(0x11, 0x12)
	export := testExport(t, 1, reals...)
	rows := testRows(reals...)
	changed, rewritten, err := l3b.BindRealTargets(
		export, rows, []string{"4/0a000002/-"}, []uint64{0x99}, []bool{false},
	)
	require.ErrorIs(t, err, l3b.ErrPublisherV2IncarnationStale)
	require.Zero(t, changed)
	require.Nil(t, rewritten)
	require.True(t, rows[1].AdminEnabled)
}

// Test_BindRealTargets_RefusesAnUnprovedList verifies that a version whose export
// does not describe one real per native row is refused before anything changes.
func Test_BindRealTargets_RefusesAnUnprovedList(t *testing.T) {
	export := testExport(t, 1, testReals(0x11)...)
	rows := testRows(testReals(0x11, 0x12)...)
	changed, rewritten, err := l3b.BindRealTargets(
		export, rows, []string{"4/0a000001/-"}, []uint64{0x11}, []bool{false},
	)
	require.Error(t, err)
	require.Zero(t, changed)
	require.Nil(t, rewritten)
	require.True(t, rows[0].AdminEnabled)
	require.True(t, rows[1].AdminEnabled)
}

// Test_BindRealTargets_RefusesAnEmptyExport verifies that a version without an
// export has no proved chain to a row.
func Test_BindRealTargets_RefusesAnEmptyExport(t *testing.T) {
	rows := testRows(testReals(0x11)...)
	changed, rewritten, err := l3b.BindRealTargets(
		nil, rows, []string{"4/0a000001/-"}, []uint64{0x11}, []bool{false},
	)
	require.Error(t, err)
	require.Zero(t, changed)
	require.Nil(t, rewritten)
	require.True(t, rows[0].AdminEnabled)
}

// Test_BindRealTargets_RefusesADuplicateExportKey verifies that an export naming
// the same destination twice proves no position for it.
func Test_BindRealTargets_RefusesADuplicateExportKey(t *testing.T) {
	first := testReal{address: ipv4(1), incarnation: 0x11, weight: 1, admin: true}
	second := testReal{address: ipv4(1), incarnation: 0x12, weight: 2, admin: true}
	export := testExport(t, 1, first, second)
	rows := testRows(testReal{address: ipv4(1), incarnation: 0x11, weight: 1, admin: true}, second)
	changed, rewritten, err := l3b.BindRealTargets(
		export, rows, []string{"4/0a000001/-"}, []uint64{0x11}, []bool{false},
	)
	require.Error(t, err)
	require.Zero(t, changed)
	require.Nil(t, rewritten)
}

// Test_BindRealTargets_RefusesAStateOfAnotherRow verifies that an export whose
// diagnostic does not describe its own row proves nothing.
func Test_BindRealTargets_RefusesAStateOfAnotherRow(t *testing.T) {
	reals := testReals(0x11, 0x12)
	export := testExport(t, 1, reals...)
	rows := testRows(reals...)
	rows[0].ConfiguredWeight++
	changed, rewritten, err := l3b.BindRealTargets(
		export, rows, []string{"4/0a000001/-"}, []uint64{0x11}, []bool{false},
	)
	require.Error(t, err)
	require.Zero(t, changed)
	require.Nil(t, rewritten)
}

// Test_BindRealTargets_KeyIncludesThePort verifies that the F03 key is the whole
// key: a destination that the export states with a port is not named by the same
// destination without one.
func Test_BindRealTargets_KeyIncludesThePort(t *testing.T) {
	port := uint32(8080)
	key := &l3bpb.RealKey{DestinationAddress: ipv4(1), Port: &port}
	enabled := true
	export, err := l3bpb.EncodeVirtualServiceExport(
		&l3bpb.VirtualService{
			Name:  "vs1",
			Reals: &l3bpb.RealList{Members: []*l3bpb.Real{{Key: key}}},
		},
		1,
		[]l3bpb.AcceptedRealState{{
			Real: &l3bpb.RealRef{
				Key:         key,
				Incarnation: binary.BigEndian.AppendUint64(nil, 0x11),
			},
			ConfiguredWeight: 1,
			AdminEnabled:     &enabled,
		}},
	)
	require.NoError(t, err)
	rows := []authority.RealStateRow{{
		Incarnation:      0x11,
		ConfiguredWeight: 1,
		AdminEnabled:     true,
	}}
	changed, _, err := l3b.BindRealTargets(
		export, rows, []string{"4/0a000001/8080"}, []uint64{0x11}, []bool{false},
	)
	require.NoError(t, err)
	require.Equal(t, 1, changed)
	require.False(t, rows[0].AdminEnabled)

	// The same destination without the port is another key.
	other := []authority.RealStateRow{{
		Incarnation:      0x11,
		ConfiguredWeight: 1,
		AdminEnabled:     true,
	}}
	_, _, err = l3b.BindRealTargets(
		export, other, []string{"4/0a000001/-"}, []uint64{0x11}, []bool{false},
	)
	require.ErrorIs(t, err, l3b.ErrPublisherV2KeyNotFound)
	require.True(t, other[0].AdminEnabled)
}

// Test_BindRealTargets_RefusesAnUnknownDescriptorField verifies that an accepted
// document this build reads only in part proves nothing.
//
// The refused body is the positive one: it carries the same descriptor, the same
// slot count and the same two diagnostics, and differs only by one unknown field
// inside the descriptor. Unknown fields are dropped and the one canonical
// comparison refuses the body, so the reason is checked explicitly: a body that
// happens to fail for another reason would prove nothing about the unknown field.
func Test_BindRealTargets_RefusesAnUnknownDescriptorField(t *testing.T) {
	reals := testReals(0x11, 0x12)
	positive := testExport(t, 1000, reals...)

	// The same body assembled by hand, so a field can be added to the descriptor.
	build := func(unknown bool) []byte {
		descriptor, err := proto.Marshal(&l3bpb.VirtualService{
			Name: "vs1",
			Reals: &l3bpb.RealList{Members: []*l3bpb.Real{
				{Key: &l3bpb.RealKey{DestinationAddress: ipv4(1)}},
				{Key: &l3bpb.RealKey{DestinationAddress: ipv4(2)}},
			}},
		})
		require.NoError(t, err)
		if unknown {
			descriptor = protowire.AppendTag(descriptor, 99, protowire.VarintType)
			descriptor = protowire.AppendVarint(descriptor, 7)
		}
		body := protowire.AppendTag(nil, 1, protowire.BytesType)
		body = protowire.AppendBytes(body, descriptor)
		body = protowire.AppendTag(body, 2, protowire.VarintType)
		body = protowire.AppendVarint(body, 1000)
		body = protowire.AppendTag(body, 3, protowire.BytesType)
		body = protowire.AppendBytes(body, acceptedRealBody(t, ipv4(1), 0x11, 1, true))
		body = protowire.AppendTag(body, 3, protowire.BytesType)
		body = protowire.AppendBytes(body, acceptedRealBody(t, ipv4(2), 0x12, 2, true))

		return body
	}
	// Without the unknown field the hand-built body is exactly the encoder's, so
	// the refused body differs from a positive one only by that field.
	require.Equal(t, positive, build(false))

	rows := testRows(reals...)
	changed, rewritten, err := l3b.BindRealTargets(
		build(true), rows, []string{"4/0a000001/-"}, []uint64{0x11}, []bool{false},
	)
	require.ErrorContains(t, err, "not the canonical encoding of its own contents")
	require.Zero(t, changed)
	require.Nil(t, rewritten)
	require.True(t, rows[0].AdminEnabled)
	require.True(t, rows[1].AdminEnabled)
}

// acceptedRealBody writes one diagnostic entry the way the F30 codec does.
func acceptedRealBody(
	t *testing.T, address []byte, incarnation uint64, weight uint32, admin bool,
) []byte {
	t.Helper()
	ref, err := proto.Marshal(&l3bpb.RealRef{
		Key:         &l3bpb.RealKey{DestinationAddress: address},
		Incarnation: binary.BigEndian.AppendUint64(nil, incarnation),
	})
	require.NoError(t, err)
	body := protowire.AppendTag(nil, 1, protowire.BytesType)
	body = protowire.AppendBytes(body, ref)
	body = protowire.AppendTag(body, 2, protowire.VarintType)
	body = protowire.AppendVarint(body, uint64(weight))
	value := uint64(0)
	if admin {
		value = 1
	}
	body = protowire.AppendTag(body, 3, protowire.VarintType)

	return protowire.AppendVarint(body, value)
}

// Test_BindRealTargets_PortPresenceIsPartOfTheKey verifies that one destination
// with an explicit zero port and the same destination without a port are two
// different F03 keys: neither names the other.
//
// Both rows carry the same address, so the only thing that separates them is the
// presence of the port, and each target is shown to change its own row and leave
// the other alone.
func Test_BindRealTargets_PortPresenceIsPartOfTheKey(t *testing.T) {
	zero := uint32(0)
	address := ipv4(1)
	withoutPort := &l3bpb.RealKey{DestinationAddress: address}
	withZero := &l3bpb.RealKey{DestinationAddress: address, Port: &zero}
	enabled := true
	export, err := l3bpb.EncodeVirtualServiceExport(
		&l3bpb.VirtualService{
			Name: "vs1",
			Reals: &l3bpb.RealList{Members: []*l3bpb.Real{
				{Key: withoutPort},
				{Key: withZero},
			}},
		},
		2,
		[]l3bpb.AcceptedRealState{
			{
				Real: &l3bpb.RealRef{
					Key:         withoutPort,
					Incarnation: binary.BigEndian.AppendUint64(nil, 0x11),
				},
				ConfiguredWeight: 1,
				AdminEnabled:     &enabled,
			},
			{
				Real: &l3bpb.RealRef{
					Key:         withZero,
					Incarnation: binary.BigEndian.AppendUint64(nil, 0x12),
				},
				ConfiguredWeight: 2,
				AdminEnabled:     &enabled,
			},
		},
	)
	require.NoError(t, err)

	// The explicit zero names the second row and only it.
	changesZero := []authority.RealStateRow{
		{Incarnation: 0x11, ConfiguredWeight: 1, AdminEnabled: true},
		{Incarnation: 0x12, ConfiguredWeight: 2, AdminEnabled: true},
	}
	changed, _, err := l3b.BindRealTargets(
		export, changesZero, []string{"4/0a000001/0"}, []uint64{0x12}, []bool{false},
	)
	require.NoError(t, err)
	require.Equal(t, 1, changed)
	require.True(t, changesZero[0].AdminEnabled)
	require.False(t, changesZero[1].AdminEnabled)

	// The absent port names the first row and only it.
	changesAbsent := []authority.RealStateRow{
		{Incarnation: 0x11, ConfiguredWeight: 1, AdminEnabled: true},
		{Incarnation: 0x12, ConfiguredWeight: 2, AdminEnabled: true},
	}
	changed, _, err = l3b.BindRealTargets(
		export, changesAbsent, []string{"4/0a000001/-"}, []uint64{0x11}, []bool{false},
	)
	require.NoError(t, err)
	require.Equal(t, 1, changed)
	require.False(t, changesAbsent[0].AdminEnabled)
	require.True(t, changesAbsent[1].AdminEnabled)
}

// Test_BindRealTargets_RefusesANonCanonicalBody verifies that a body which is not
// the canonical encoding of its own contents proves nothing: here the diagnostics
// are written in the wrong order.
func Test_BindRealTargets_RefusesANonCanonicalBody(t *testing.T) {
	descriptor, err := proto.Marshal(&l3bpb.VirtualService{
		Name: "vs1",
		Reals: &l3bpb.RealList{Members: []*l3bpb.Real{
			{Key: &l3bpb.RealKey{DestinationAddress: ipv4(1)}},
			{Key: &l3bpb.RealKey{DestinationAddress: ipv4(2)}},
		}},
	})
	require.NoError(t, err)
	body := protowire.AppendTag(nil, 1, protowire.BytesType)
	body = protowire.AppendBytes(body, descriptor)
	body = protowire.AppendTag(body, 3, protowire.BytesType)
	body = protowire.AppendBytes(body, acceptedRealBody(t, ipv4(2), 0x12, 2, true))
	body = protowire.AppendTag(body, 3, protowire.BytesType)
	body = protowire.AppendBytes(body, acceptedRealBody(t, ipv4(1), 0x11, 1, true))
	rows := testRows(testReals(0x11, 0x12)...)
	changed, rewritten, err := l3b.BindRealTargets(
		body, rows, []string{"4/0a000001/-"}, []uint64{0x11}, []bool{false},
	)
	require.Error(t, err)
	require.Zero(t, changed)
	require.Nil(t, rewritten)
	require.True(t, rows[0].AdminEnabled)
}

// Test_BindRealTargets_RefusesADuplicatedSingleField verifies that a single-valued
// field written twice is refused instead of silently keeping the last value.
func Test_BindRealTargets_RefusesADuplicatedSingleField(t *testing.T) {
	reals := testReals(0x11)
	export := testExport(t, 5, reals...)
	twice := append([]byte(nil), export...)
	twice = protowire.AppendTag(twice, 2, protowire.VarintType)
	twice = protowire.AppendVarint(twice, 5)
	rows := testRows(reals...)
	changed, rewritten, err := l3b.BindRealTargets(
		twice, rows, []string{"4/0a000001/-"}, []uint64{0x11}, []bool{false},
	)
	require.Error(t, err)
	require.Zero(t, changed)
	require.Nil(t, rewritten)
	require.True(t, rows[0].AdminEnabled)
}
