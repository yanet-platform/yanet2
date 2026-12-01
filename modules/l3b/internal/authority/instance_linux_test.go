package authority_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// Test_InstanceOwner_ClosedOwnerPrimitives verifies retry identity and atomic
// retained-claim ownership changes after fenced exit.
func Test_InstanceOwner_ClosedOwnerPrimitives(t *testing.T) {
	const childMarker = "l3b-reopen-seed"
	if len(os.Args) >= 2 && os.Args[len(os.Args)-2] == childMarker {
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		defer backing.Close()
		reader := bufio.NewReader(os.Stdin)
		_, err = reader.ReadByte()
		require.NoError(t, err)
		values, seeded := testutils.SeedReopenClaims(backing)
		require.True(t, seeded)
		if os.Args[len(os.Args)-1] == "partial" {
			require.True(t, testutils.ForcePartialRosterCleanup(backing))
		}
		require.NoError(t, unix.Sendmsg(
			int(os.Stdout.Fd()),
			[]byte{1},
			unix.UnixRights(int(backing.Fd())),
			nil,
			0,
		))
		require.NoError(t, json.NewEncoder(os.Stdout).Encode(values))
		_, err = reader.ReadByte()
		require.NoError(t, err)
		return
	}
	t.Run("completed cleanup", func(t *testing.T) {
		testClosedOwnerPrimitives(t, childMarker, false)
	})
	t.Run("partial cleanup", func(t *testing.T) {
		testClosedOwnerPrimitives(t, childMarker, true)
	})
}

// testClosedOwnerPrimitives keeps a readable duplicate of the owner backing.
func testClosedOwnerPrimitives(t *testing.T, childMarker string, partial bool) {
	t.Helper()
	blockBytes := make([]uint64, 14)
	for idx := range blockBytes {
		blockBytes[idx] = 64
	}
	profile, err := authority.NewInstanceProfile(7, 2, 1, 14, blockBytes)
	require.NoError(t, err)
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	input, release, err := os.Pipe()
	require.NoError(t, err)
	defer input.Close()
	defer release.Close()
	channels, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	require.NoError(t, err)
	ready := os.NewFile(uintptr(channels[0]), "l3b-reopen-ready")
	output := os.NewFile(uintptr(channels[1]), "l3b-reopen-output")
	defer ready.Close()
	defer output.Close()
	executable, err := os.Executable()
	require.NoError(t, err)
	mode := "complete"
	if partial {
		mode = "partial"
	}
	arguments := []string{executable, "-test.run=^Test_InstanceOwner_ClosedOwnerPrimitives$", "--", childMarker, mode}
	control, err := owner.StartParticipant(0, executable, arguments, [3]*os.File{input, output, output})
	require.NoError(t, err)
	t.Cleanup(func() { _ = control.Kill(); _, _ = control.Wait() })
	require.NoError(t, output.Close())
	dataplane, err := owner.StartParticipant(1, "/bin/true", []string{"true"}, [3]*os.File{})
	require.NoError(t, err)
	_, err = dataplane.Wait()
	require.NoError(t, err)
	_, err = release.Write([]byte{1})
	require.NoError(t, err)
	payload := make([]byte, 1)
	rights := make([]byte, unix.CmsgSpace(4))
	readBytes, rightsBytes, _, _, err := unix.Recvmsg(int(ready.Fd()), payload, rights, 0)
	require.NoError(t, err)
	require.Equal(t, 1, readBytes)
	messages, err := unix.ParseSocketControlMessage(rights[:rightsBytes])
	require.NoError(t, err)
	require.Len(t, messages, 1)
	descriptors, err := unix.ParseUnixRights(&messages[0])
	require.NoError(t, err)
	require.Len(t, descriptors, 1)
	backing := os.NewFile(uintptr(descriptors[0]), "l3b-reopen-snapshot")
	require.NotNil(t, backing)
	defer backing.Close()
	var values testutils.ReopenFixtureValues
	require.NoError(t, json.NewDecoder(ready).Decode(&values))
	require.NotZero(t, values.ControlParticipant)
	require.NotZero(t, values.DataParticipant)

	require.True(t, owner.FinishClose(1))
	require.False(t, owner.FinishFencedClose(1))
	releaseExpected := authority.RosterReleaseExpectation{
		Slot: 1,
		Cell: 7,
		Allocation: authority.AllocationReference{
			Location: values.RosterLocation,
			Identity: values.RosterIdentity,
		},
		Operation: values.RosterOperation,
	}
	require.False(t, owner.ReleaseEpochRoster(1, releaseExpected))
	rotated, rotatedOK := owner.RotateParticipants(1)
	require.False(t, rotatedOK)
	require.Nil(t, rotated)
	_, err = release.Write([]byte{1})
	require.NoError(t, err)
	exit, err := control.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
	require.True(t, owner.FinishFencedClose(1))

	invalidReleases := []struct {
		name   string
		mutate func(*authority.RosterReleaseExpectation)
	}{
		{name: "wrong slot", mutate: func(expected *authority.RosterReleaseExpectation) { expected.Slot = 0 }},
		{name: "wrong cell", mutate: func(expected *authority.RosterReleaseExpectation) { expected.Cell++ }},
		{name: "wrong location", mutate: func(expected *authority.RosterReleaseExpectation) { expected.Allocation.Location++ }},
		{name: "wrong identity", mutate: func(expected *authority.RosterReleaseExpectation) { expected.Allocation.Identity++ }},
		{name: "wrong operation", mutate: func(expected *authority.RosterReleaseExpectation) { expected.Operation++ }},
	}
	if partial {
		invalidReleases = invalidReleases[3:]
	}
	for _, tc := range invalidReleases {
		expected := releaseExpected
		tc.mutate(&expected)
		require.False(t, owner.ReleaseEpochRoster(1, expected), tc.name)
	}
	require.True(t, owner.ReleaseEpochRoster(1, releaseExpected))
	if partial {
		return
	}
	for _, tc := range invalidReleases[1:] {
		expected := releaseExpected
		tc.mutate(&expected)
		require.False(t, owner.ReleaseEpochRoster(1, expected), "completed retry: "+tc.name)
	}
	require.True(t, owner.ReleaseEpochRoster(1, releaseExpected), "identical completed retry")
	rotated, rotatedOK = owner.RotateParticipants(1)
	require.True(t, rotatedOK)
	require.Len(t, rotated, 2)
	require.NotEqual(t, values.ControlParticipant, rotated[0])
	require.NotEqual(t, values.DataParticipant, rotated[1])
	stale, staleOK := owner.RotateParticipants(1)
	require.False(t, staleOK)
	require.Nil(t, stale)
	require.ErrorIs(t, owner.ProveExit(), authority.ErrExitUnproved, "old proof cannot prove the fresh roster")

	retained := authority.TerminalClaimExpectation{
		Cell:  6,
		Block: 6,
		Allocation: authority.AllocationReference{
			Location: values.RetainedLocation,
			Identity: values.RetainedIdentity,
		},
		Operation: values.RetainedOperation,
		Terminal:  true,
	}
	second := authority.TerminalClaimExpectation{
		Cell:  5,
		Block: 5,
		Allocation: authority.AllocationReference{
			Location: values.SecondLocation,
			Identity: values.SecondIdentity,
		},
		Operation: values.SecondOperation,
		Terminal:  true,
	}
	before, ok := testutils.SnapshotReopenClaims(backing)
	require.True(t, ok)
	require.Equal(t, values.ControlParticipant, before.RetainedOwner)
	require.Equal(t, values.ControlParticipant, before.SecondOwner)
	require.False(t, owner.RebindRetainedClaims(1, []authority.TerminalClaimExpectation{retained}))
	afterSingle, ok := testutils.SnapshotReopenClaims(backing)
	require.True(t, ok)
	require.Equal(t, before, afterSingle)
	wrongSecond := second
	wrongSecond.Operation++
	require.False(t, owner.RebindRetainedClaims(1, []authority.TerminalClaimExpectation{retained, wrongSecond}))
	afterWrongSecond, ok := testutils.SnapshotReopenClaims(backing)
	require.True(t, ok)
	require.Equal(t, before, afterWrongSecond)
	require.True(t, owner.RebindRetainedClaims(1, []authority.TerminalClaimExpectation{retained, second}))
	afterComplete, ok := testutils.SnapshotReopenClaims(backing)
	require.True(t, ok)
	expectedSnapshot := before
	expectedSnapshot.RetainedOwner = rotated[0]
	expectedSnapshot.SecondOwner = rotated[0]
	require.Equal(t, expectedSnapshot, afterComplete)
	require.False(t, owner.RebindRetainedClaims(1, []authority.TerminalClaimExpectation{retained, second}))
	require.False(t, owner.RebindRetainedClaims(2, []authority.TerminalClaimExpectation{retained}))
}

// Test_InstanceOwner_ClosesAfterChildLeaves verifies that a live mapping does
// not prevent close after its participant leaves.
func Test_InstanceOwner_ClosesAfterChildLeaves(t *testing.T) {
	testInstanceOwnerClose(t, false, 0, false)
}

// Test_InstanceOwner_FencedCloseRequiresExactExit verifies that an abandoned
// enrollment remains held until the same supervisor proves the roster exited.
func Test_InstanceOwner_FencedCloseRequiresExactExit(t *testing.T) {
	testInstanceOwnerClose(t, true, 0, false)
}

func Test_InstanceOwner_FencedCloseRequiresHelperExit(t *testing.T) {
	testInstanceOwnerClose(t, true, 1, true)
}

func Test_InstanceOwner_FencedCloseRequiresHelperLaunch(t *testing.T) {
	testInstanceOwnerClose(t, true, 1, false)
}

func testInstanceOwnerClose(t *testing.T, interrupted bool, helpers uint16, launchHelper bool) {
	t.Helper()
	const childMarker = "l3b-profiled-child"
	profile, err := authority.NewInstanceProfile(7, 1, 1, 2, []uint64{64, 64})
	require.NoError(t, err)
	if os.Args[len(os.Args)-1] == childMarker {
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, backing.Close()) })
		wrong, err := authority.NewInstanceProfile(7, 1, 1, 2, []uint64{56, 72})
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(backing, wrong)
		require.ErrorContains(t, err, "attachment refused")
		require.Nil(t, participant)
		participant, err = authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, participant.Close()) })
		require.ErrorContains(t, participant.PublishGuestCatalogue(), "not enrolled")
		require.ErrorContains(t, participant.Enter(1, 1, incarnation), "enrollment refused")
		require.ErrorContains(t, participant.Enter(0, 1, incarnation+1), "enrollment refused")
		require.NoError(t, participant.Enter(0, 1, incarnation))
		require.ErrorContains(t, participant.Enter(0, 1, incarnation), "enrollment refused")
		alias := *participant
		start := make(chan struct{})
		results := make(chan error, 2)
		for _, attached := range []*authority.InstanceParticipant{participant, &alias} {
			go func() {
				<-start
				results <- attached.PublishGuestCatalogue()
			}()
		}
		close(start)
		first, second := <-results, <-results
		if first != nil {
			first, second = second, first
		}
		require.NoError(t, first)
		require.ErrorContains(t, second, "publication refused")
		participant.Leave()
		for _, id := range [][3]uint64{{1, 1, incarnation}, {0, 2, incarnation}, {0, 1, incarnation + 1}} {
			_, err := participant.ReadCatalogue(uint32(id[0]), id[1], id[2], nil)
			require.ErrorContains(t, err, "refused")
		}
		header, err := participant.ReadCatalogue(0, 1, incarnation, nil)
		require.NoError(t, err)
		require.NotZero(t, header.Identity)
		require.NotZero(t, header.Location)
		require.Zero(t, header.Count)
		_, err = alias.ReadCatalogue(0, 1, incarnation, &header)
		require.NoError(t, err)
		foreign, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		testPolicyReservation(t, participant, foreign, incarnation)
		_, err = foreign.ReadCatalogue(0, 1, incarnation, &header)
		require.ErrorContains(t, err, "invalid")
		require.NoError(t, foreign.Close())
		stale := header
		stale.Identity++
		_, err = participant.ReadCatalogue(0, 1, incarnation, &stale)
		require.ErrorContains(t, err, "stale")
		stale.Location = 0
		_, err = participant.ReadCatalogue(0, 1, incarnation, &stale)
		require.ErrorContains(t, err, "invalid")
		require.NoError(t, participant.Enter(0, 1, incarnation))
		_, err = fmt.Fprintln(os.Stdout, "l3b enrolled")
		require.NoError(t, err)
		parent := bufio.NewReader(os.Stdin)
		_, err = parent.ReadByte()
		require.NoError(t, err)
		participant.Leave()
		require.ErrorContains(t, alias.PublishGuestCatalogue(), "not enrolled")
		_, err = participant.ReadCatalogue(0, 1, incarnation, &header)
		require.ErrorContains(t, err, "refused")
		require.ErrorContains(t, participant.Enter(0, 1, incarnation), "enrollment refused")
		_, err = fmt.Fprintln(os.Stdout, "l3b left")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, parent)
		require.NoError(t, err)
		require.NoError(t, alias.Close())
		require.ErrorContains(t, participant.Enter(0, 1, incarnation), "enrollment refused")
		return
	}

	owner, err := authority.NewInstanceOwnerWithHelpers(profile, helpers)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	var helper *os.Process
	if launchHelper {
		helper, err = owner.StartHelper(0, "/bin/sleep", []string{"sleep", "300"})
		if helper != nil {
			t.Cleanup(func() { _ = helper.Kill(); _, _ = helper.Wait() })
		}
		require.NoError(t, err)
	}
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
	t.Setenv("YANET_L3B_PARTICIPANT_INCARNATION", "stale-parent-value")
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
	require.Equal(t, "l3b enrolled\n", marker)
	duplicate, err := owner.StartParticipant(0, executable, arguments, [3]*os.File{})
	require.Nil(t, duplicate)
	require.ErrorContains(t, err, "assignment refused")
	require.False(t, owner.FinishClose(1), "the live child still owns the slot")
	require.ErrorIs(t, owner.ProveExit(), authority.ErrExitUnproved)
	if interrupted {
		require.False(t, owner.FinishFencedClose(1), "live launch pidfd is not exit proof")
		require.False(t, owner.FinishClose(1), "refused cleanup must preserve enrollment")
		require.NoError(t, process.Kill())
		exit, err := process.Wait()
		require.NoError(t, err)
		require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal())
		require.False(t, owner.FinishClose(1), "exit alone does not clear enrollment")
		if helpers != 0 {
			require.ErrorIs(t, owner.ProveExit(), authority.ErrExitUnproved)
			require.False(t, owner.FinishFencedClose(1), "writer exit alone is insufficient")
			require.False(t, owner.FinishClose(1), "refusal must preserve the writer enrollment")
			if helper == nil {
				late, err := owner.StartHelper(0, "/bin/true", []string{"true"})
				require.Error(t, err)
				require.Nil(t, late)
				return
			}
			require.NoError(t, helper.Kill())
			_, err := helper.Wait()
			require.NoError(t, err)
		}
		require.False(t, owner.FinishFencedClose(2), "wrong closed epoch")
		require.False(t, owner.FinishClose(1), "wrong epoch must not clear enrollment")
		require.True(t, owner.FinishFencedClose(1))
		require.True(t, owner.FinishFencedClose(1), "same fenced close may be retried")
		return
	}
	_, err = release.Write([]byte{1})
	require.NoError(t, err)
	marker, err = reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b left\n", marker)
	require.True(t, owner.FinishClose(1), "neutral mapping must not hold admission")
	require.ErrorIs(t, owner.ProveExit(), authority.ErrExitUnproved, "the mapped child is still alive")
	require.NoError(t, release.Close())
	remaining, err := io.ReadAll(reader)
	require.NoError(t, err)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success(), "%s", remaining)
	require.NoError(t, owner.ProveExit())
	require.True(t, owner.FinishClose(1))
}

// Independent attachments have distinct Go locks; only the shared enrollment
// and pool claim can exclude the conflicting preparations.
func testPolicyReservation(t *testing.T, first, second *authority.InstanceParticipant, incarnation uint64) {
	t.Helper()
	p := &pb.PolicyBinding{Source: []byte("a"), Key: []byte("bc"), Revision: []byte("1"), Policy: &pb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}}}
	_, err := first.ReservePolicy(0, 1, incarnation, &pb.PolicyBinding{})
	require.Error(t, err)
	large := proto.CloneOf(p)
	large.Key = make([]byte, 64)
	_, err = first.ReservePolicy(0, 1, incarnation, large)
	require.Error(t, err)
	q := proto.CloneOf(p)
	q.Policy = &pb.PolicyBinding_Rules{Rules: &pb.NativeRules{Rules: []*aclpb.Rule{{Counter: "deny", Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}}}}
	type result struct {
		owner   *authority.InstanceParticipant
		policy  *pb.PolicyBinding
		receipt authority.PolicyReservation
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, r := range []result{{owner: first, policy: p}, {owner: second, policy: q}} {
		go func() { <-start; r.receipt, r.err = r.owner.ReservePolicy(0, 1, incarnation, r.policy); results <- r }()
	}
	close(start)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	require.NoError(t, winner.err)
	require.Error(t, loser.err)
	require.NoError(t, winner.owner.CheckPolicy(0, 1, incarnation, winner.policy, winner.receipt))
	require.Error(t, winner.owner.CheckPolicy(0, 1, incarnation, loser.policy, winner.receipt))
	other := proto.CloneOf(winner.policy)
	other.Source = []byte("ab")
	other.Key = []byte("c")
	require.Error(t, winner.owner.CheckPolicy(0, 1, incarnation, other, winner.receipt))
	_, err = loser.owner.ReservePolicy(0, 1, incarnation, other)
	require.Error(t, err)
}
