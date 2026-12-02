package l3b_test

import (
	"bufio"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// inheritedBackingDescriptor is the invariant descriptor number of the backing
// duplicate the supervisor passes after the handoff channel and the manifest.
const inheritedBackingDescriptor = 5

// startPublisherV2Reader starts the dataplane participant of the cohort and waits
// until it holds its slot. The writer admits only a complete cohort, so every
// control-plane test needs the reader first.
func startPublisherV2Reader(
	t *testing.T,
	owner *authority.InstanceOwner,
	marker string,
) {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	input, release, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = input.Close() })
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = ready.Close() })
	reader, err := owner.StartParticipant(
		int(authority.PublisherV2DataplaneSlot), executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", marker},
		[3]*os.File{input, output, output},
	)
	if reader != nil {
		t.Cleanup(func() {
			_ = reader.Kill()
			_, _ = reader.Wait()
		})
	}
	require.NoError(t, err)
	watchdog := time.AfterFunc(10*time.Second, func() { _ = reader.Kill() })
	defer watchdog.Stop()
	require.NoError(t, output.Close())
	line, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b publisher v2 reader enrolled\n", line)
	t.Cleanup(func() {
		_ = release.Close()
		_, _ = reader.Wait()
	})
}

// readerChild is the dataplane participant body shared by the stop tests.
func readerChild(t *testing.T, profile *authority.InstanceProfile, epoch uint64) {
	incarnation, err := authority.ParticipantIncarnation()
	require.NoError(t, err)
	backing, err := authority.ReceiveBacking(3)
	require.NoError(t, err)
	participant, err := authority.AttachParticipant(backing, profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, participant.Close()) })
	require.NoError(t, participant.Enter(authority.PublisherV2DataplaneSlot, epoch, incarnation))
	require.True(t, testutils.MarkPublisherV2Ready(participant, profile, backing.Fd(), epoch, incarnation, 1))
	require.NoError(t, backing.Close())
	_, err = io.WriteString(os.Stdout, "l3b publisher v2 reader enrolled\n")
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
	require.NoError(t, err)
	participant.Leave()
}

// Test_PublisherV2Authority_StopRefusesUnknownWord verifies that Stop reports a
// word it never wrote, does not rewrite it, and does not release the enrollment:
// the word is still there when the domain is read again.
func Test_PublisherV2Authority_StopRefusesUnknownWord(t *testing.T) {
	const readerMarker = "l3b-stop-unknown-reader"
	const writerMarker = "l3b-stop-unknown-writer"
	launch, _, profile := publisherV2LaunchHandoff(t)

	switch os.Args[len(os.Args)-1] {
	case readerMarker:
		readerChild(t, profile, launch.Epoch)
		return
	case writerMarker:
		_, childCfg, _ := publisherV2LaunchHandoff(t)
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		// The backing arrives on an inherited descriptor after the handoff channel
		// and the manifest, so the exact word can be written and read back through
		// a second mapping of the same bytes.
		backingFD := uintptr(inheritedBackingDescriptor)
		live, err := l3b.BootstrapPublisherV2Authority(childCfg)
		require.NoError(t, err)
		require.True(t, live.Admitted())
		require.True(t, testutils.SetWriterDomainAdmission(profile, backingFD, launch.Epoch, incarnation, 7))
		err = live.Stop()
		require.ErrorContains(t, err, "unknown admission word 7")
		word, ok := testutils.ReadWriterDomainAdmission(profile, uintptr(backingFD), launch.Epoch, incarnation)
		require.True(t, ok, "the retained domain is still readable")
		require.Equal(t, uint64(7), word, "the unknown word is not rewritten")
		// The slot was not released: the same CP is still enrolled in it.
		held, heldIncarnation, ok := testutils.ReadEnrollment(uintptr(backingFD), 0)
		require.True(t, ok, "the roster is still readable")
		require.Equal(t, launch.Epoch, held, "the control plane still holds its slot")
		require.Equal(t, incarnation, heldIncarnation)
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 unknown retained\n")
		require.NoError(t, err)
		return
	}

	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	startPublisherV2Reader(t, owner, readerMarker)
	inheritedBacking, err := owner.BackingDescriptor()
	require.NoError(t, err)
	t.Cleanup(func() { _ = inheritedBacking.Close() })

	executable, err := os.Executable()
	require.NoError(t, err)
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	process, err := owner.StartParticipantWithFiles(
		0, executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", writerMarker},
		[3]*os.File{os.Stdin, output, output},
		[]*os.File{workerManifestFixture(t, int(launch.Workers)), inheritedBacking},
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
	require.Equal(t, "l3b publisher v2 unknown retained\n", line)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}

// Test_PublisherV2Authority_StopIsZeroBeforeLeave verifies that a normal Stop
// leaves the shared word at zero: it is read back through a second mapping of the
// same backing after the participant released its own.
func Test_PublisherV2Authority_StopIsZeroBeforeLeave(t *testing.T) {
	const readerMarker = "l3b-stop-normal-reader"
	const writerMarker = "l3b-stop-normal-writer"
	launch, _, profile := publisherV2LaunchHandoff(t)

	switch os.Args[len(os.Args)-1] {
	case readerMarker:
		readerChild(t, profile, launch.Epoch)
		return
	case writerMarker:
		_, childCfg, _ := publisherV2LaunchHandoff(t)
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backingFD := uintptr(inheritedBackingDescriptor)
		live, err := l3b.BootstrapPublisherV2Authority(childCfg)
		require.NoError(t, err)
		require.True(t, live.Admitted())
		require.NoError(t, live.Stop())
		require.False(t, live.Admitted())
		_, _, err = live.PrepareCreate(nil)
		require.Equal(t, codes.Unavailable, status.Code(err))
		_, err = live.CreateService(nil)
		require.Equal(t, codes.Unavailable, status.Code(err))
		_, err = live.CreateVirtualService(nil)
		require.Equal(t, codes.Unavailable, status.Code(err))
		_, err = live.UpdateRealServerState(nil)
		require.Equal(t, codes.Unavailable, status.Code(err))
		_, err = live.ReadAcceptedServicePolicy(t.Context(), "svc")
		require.Equal(t, codes.Unavailable, status.Code(err))
		word, ok := testutils.ReadWriterDomainAdmission(profile, uintptr(backingFD), launch.Epoch, incarnation)
		require.True(t, ok, "the domain is still readable through the kept descriptor")
		require.Equal(t, uint64(0), word, "the word was closed before the slot was released")
		// The slot is released only after the confirmed zero: Leave clears the
		// held epoch and keeps the assigned incarnation, and that is the exact
		// normal shape, not both zeros.
		held, heldIncarnation, ok := testutils.ReadEnrollment(uintptr(backingFD), 0)
		require.True(t, ok, "the roster is still readable")
		require.Equal(t, uint64(0), held, "the held epoch is cleared")
		require.Equal(t, incarnation, heldIncarnation, "the assignment stays recorded")
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 closed zero\n")
		require.NoError(t, err)
		return
	}

	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	startPublisherV2Reader(t, owner, readerMarker)
	inheritedBacking, err := owner.BackingDescriptor()
	require.NoError(t, err)
	t.Cleanup(func() { _ = inheritedBacking.Close() })

	executable, err := os.Executable()
	require.NoError(t, err)
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	process, err := owner.StartParticipantWithFiles(
		0, executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", writerMarker},
		[3]*os.File{os.Stdin, output, output},
		[]*os.File{workerManifestFixture(t, int(launch.Workers)), inheritedBacking},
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
	require.Equal(t, "l3b publisher v2 closed zero\n", line)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}
