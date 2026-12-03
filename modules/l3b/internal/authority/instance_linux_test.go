package authority_test

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Test_InstanceOwner_ClosesAfterChildLeaves verifies that a live mapping does
// not prevent close after its participant leaves.
func Test_InstanceOwner_ClosesAfterChildLeaves(t *testing.T) {
	testInstanceOwnerClose(t, false)
}

// Test_InstanceOwner_FencedCloseRequiresExactExit verifies that an abandoned
// enrollment remains held until the same supervisor proves the roster exited.
func Test_InstanceOwner_FencedCloseRequiresExactExit(t *testing.T) {
	testInstanceOwnerClose(t, true)
}

func testInstanceOwnerClose(t *testing.T, interrupted bool) {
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
		_, err = fmt.Fprintln(os.Stdout, "l3b enrolled")
		require.NoError(t, err)
		parent := bufio.NewReader(os.Stdin)
		_, err = parent.ReadByte()
		require.NoError(t, err)
		participant.Leave()
		require.ErrorContains(t, alias.PublishGuestCatalogue(), "not enrolled")
		require.ErrorContains(t, participant.Enter(0, 1, incarnation), "enrollment refused")
		_, err = fmt.Fprintln(os.Stdout, "l3b left")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, parent)
		require.NoError(t, err)
		require.NoError(t, alias.Close())
		require.ErrorContains(t, participant.Enter(0, 1, incarnation), "enrollment refused")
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
