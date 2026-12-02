package l3b_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// workerManifestBytes encodes a manifest with the given composition in the
// canonical layout.
func workerManifestBytes(t *testing.T, workers int) []byte {
	t.Helper()
	total := authority.WorkerManifestPrefixBytes + workers*12 + workers*12 +
		authority.WorkerManifestTrailerBytes
	var buffer bytes.Buffer
	buffer.WriteString(authority.WorkerAssignmentTag)
	put32 := func(value uint32) {
		var word [4]byte
		binary.BigEndian.PutUint32(word[:], value)
		buffer.Write(word[:])
	}
	put16 := func(value uint16) {
		var half [2]byte
		binary.BigEndian.PutUint16(half[:], value)
		buffer.Write(half[:])
	}
	put32(uint32(total))
	put32(uint32(workers))
	put32(uint32(workers))
	put32(0)
	for worker := 0; worker < workers; worker++ {
		put32(uint32(worker))
		put16(uint16(worker + 1))
		put16(0)
		put32(1)
		put32(0)
		put32(uint32(worker))
		buffer.WriteByte(1)
		buffer.Write([]byte{0, 0, 0})
	}
	sealedManifest, err := authority.SealWorkerAssignmentManifest(buffer.Bytes())
	require.NoError(t, err)

	return sealedManifest.Bytes
}

// workerManifestFixture seals a manifest and returns a read-only descriptor of
// it, which is the form the supervisor hands over.
func workerManifestFixture(t *testing.T, workers int) *os.File {
	t.Helper()
	fd, err := unix.MemfdCreate("worker-manifest",
		unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	require.NoError(t, err)
	writer := os.NewFile(uintptr(fd), "worker-manifest")
	_, err = writer.Write(workerManifestBytes(t, workers))
	require.NoError(t, err)
	_, err = writer.Seek(0, io.SeekStart)
	require.NoError(t, err)
	_, err = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS,
		unix.F_SEAL_SEAL|unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_WRITE)
	require.NoError(t, err)
	reader, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	t.Cleanup(func() { _ = reader.Close() })

	return reader
}

// publisherV2LaunchHandoff is one launch, its exact profile and the assignment
// that names that profile.
func publisherV2LaunchHandoff(t *testing.T) (
	authority.PublisherV2Launch, *l3b.Config, *authority.InstanceProfile,
) {
	t.Helper()
	launch := authority.PublisherV2Launch{
		Epoch:        1,
		Instance:     42,
		Participants: 2,
		Guards:       10,
		Workers:      1,
		Receipts: authority.Block11Capacity{
			MutationSlots:   4,
			EpochRecoveries: 2,
		},
		Writer: authority.Block12Capacity{
			Permits:           16,
			MutationSlots:     4,
			TargetHeads:       8,
			HealthAssignments: 3,
			HealthStreams:     1,
			HealthCheckers:    6,
			HealthOutcomes:    4,
			HealthObligations: 2,
		},
	}
	profile, err := launch.Profile()
	require.NoError(t, err)
	instance, digest, err := profile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	cfg := &l3b.Config{
		PublisherV2: &l3b.PublisherV2Assignment{
			ExpectedInstance:         instance,
			ExpectedWorkers:          1,
			PermitCapacity:           uint32(launch.Writer.Permits),
			MutationSlots:            uint32(launch.Writer.MutationSlots),
			ModuleTargetHeads:        uint32(launch.Writer.TargetHeads),
			HealthAssignments:        uint32(launch.Writer.HealthAssignments),
			HealthStreams:            uint32(launch.Writer.HealthStreams),
			HealthCheckers:           uint32(launch.Writer.HealthCheckers),
			HealthOutcomes:           uint32(launch.Writer.HealthOutcomes),
			HealthDisableObligations: uint32(launch.Writer.HealthObligations),
			ProfileDigest:            hex.EncodeToString(digest[:]),
		},
	}

	return launch, cfg, profile
}

// Test_BootstrapPublisherV2Authority_AbsentIsNotALaunch verifies that a v1
// process keeps its path: no launch variable means no attachment.
func Test_BootstrapPublisherV2Authority_AbsentIsNotALaunch(t *testing.T) {
	_, cfg, _ := publisherV2LaunchHandoff(t)
	// Absent, not empty: an empty value is a broken transfer and is refused, so
	// the variable has to be removed for this test to be about absence.
	t.Setenv(authority.PublisherV2LaunchEnv, "")
	require.NoError(t, os.Unsetenv(authority.PublisherV2LaunchEnv))

	live, err := l3b.BootstrapPublisherV2Authority(cfg)
	require.NoError(t, err)
	require.Nil(t, live)
}

// Test_BootstrapPublisherV2Authority_RefusesTheEnvelope verifies that a launch
// envelope this build cannot describe is an error, not a fallback. These refusals
// happen before any descriptor is read, so they run in this process.
func Test_BootstrapPublisherV2Authority_RefusesTheEnvelope(t *testing.T) {
	_, cfg, _ := publisherV2LaunchHandoff(t)

	// A malformed envelope is an error, not a fallback.
	t.Setenv(authority.PublisherV2LaunchEnv, "{")
	live, err := l3b.BootstrapPublisherV2Authority(cfg)
	require.Nil(t, live)
	require.ErrorContains(t, err, "publisher_v2 launch")

	// An empty value is a broken transfer, not an absent one.
	t.Setenv(authority.PublisherV2LaunchEnv, "")
	live, err = l3b.BootstrapPublisherV2Authority(cfg)
	require.Nil(t, live)
	require.ErrorContains(t, err, "publisher_v2 launch is empty")

	// A launch missing the configured assignment is refused, but only after the
	// sealed manifest is proved; that case runs in the child below.
}

// Test_BootstrapPublisherV2Authority_ManifestHandoff runs the bootstrap in a child
// process with one chosen descriptor on fd 4, the way the supervisor hands it
// over. A fixed descriptor number belongs to the child: this test process never
// dups over descriptor 4 and never closes a descriptor it does not own.
func Test_BootstrapPublisherV2Authority_ManifestHandoff(t *testing.T) {
	if os.Getenv("L3B_MANIFEST_TEST_CHILD") == "1" {
		mode := os.Getenv("L3B_MANIFEST_TEST_MODE")
		launch, cfg, _ := publisherV2LaunchHandoff(t)
		encoded, err := authority.EncodePublisherV2Launch(launch)
		require.NoError(t, err)
		t.Setenv(authority.PublisherV2LaunchEnv, encoded)

		switch mode {
		case "no-config":
			cfg = nil
		case "empty-config":
			cfg = &l3b.Config{}
		case "mismatched-digest":
			// A launch that names another profile is refused by digest.
			other := launch
			other.Writer.Permits = 15
			otherProfile, err := other.Profile()
			require.NoError(t, err)
			_, otherDigest, err := otherProfile.PublisherV2ProfileIdentity()
			require.NoError(t, err)
			assignment := *cfg.PublisherV2
			assignment.ProfileDigest = hex.EncodeToString(otherDigest[:])
			mismatched := *cfg
			mismatched.PublisherV2 = &assignment
			cfg = &mismatched
		}

		live, err := l3b.BootstrapPublisherV2Authority(cfg)
		require.Nil(t, live)
		require.Error(t, err)
		_, writeError := io.WriteString(os.Stdout, err.Error()+"\n")
		require.NoError(t, writeError)
		return
	}

	// The child's first inherited descriptor is a placeholder for 3, so the
	// manifest lands on 4 exactly as it does in the supervisor.
	run := func(t *testing.T, mode string, manifest *os.File) string {
		t.Helper()
		command := exec.Command(os.Args[0],
			"-test.run=^Test_BootstrapPublisherV2Authority_ManifestHandoff$")
		command.Env = append(os.Environ(),
			"L3B_MANIFEST_TEST_CHILD=1", "L3B_MANIFEST_TEST_MODE="+mode)
		command.ExtraFiles = []*os.File{os.Stdin}
		if manifest != nil {
			command.ExtraFiles = append(command.ExtraFiles, manifest)
		}
		output, err := command.Output()
		require.NoError(t, err, string(output))

		return string(output)
	}

	launch, _, _ := publisherV2LaunchHandoff(t)
	workers := int(launch.Workers)

	// A missing descriptor, and a configuration that is missing or empty, are all
	// refused after the manifest is proved.
	require.Contains(t, run(t, "no-descriptor", nil), "manifest")
	require.Contains(t, run(t, "no-config", workerManifestFixture(t, workers)),
		"requires the configured assignment")
	require.Contains(t, run(t, "empty-config", workerManifestFixture(t, workers)),
		"requires the configured assignment")

	// Valid bytes in a read-only descriptor without the required seals are not a
	// sealed manifest. The fixture is a memfd that was never sealed, so the refusal
	// comes from the seal set itself and does not depend on what the temporary
	// filesystem supports.
	unsealedFD, err := unix.MemfdCreate("unsealed-manifest",
		unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	require.NoError(t, err)
	unsealed := os.NewFile(uintptr(unsealedFD), "unsealed-manifest")
	t.Cleanup(func() { _ = unsealed.Close() })
	_, err = unsealed.Write(workerManifestBytes(t, workers))
	require.NoError(t, err)
	_, err = unsealed.Seek(0, io.SeekStart)
	require.NoError(t, err)
	unsealedRead, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", unsealedFD))
	require.NoError(t, err)
	t.Cleanup(func() { _ = unsealedRead.Close() })
	require.Contains(t, run(t, "unsealed", unsealedRead), "not sealed")

	// The same valid bytes on a writable sealed descriptor are not the protected
	// input either: the access mode is proved separately from the seals.
	fd, err := unix.MemfdCreate("writable-manifest",
		unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	require.NoError(t, err)
	writable := os.NewFile(uintptr(fd), "writable-manifest")
	t.Cleanup(func() { _ = writable.Close() })
	_, err = writable.Write(workerManifestBytes(t, workers))
	require.NoError(t, err)
	_, err = writable.Seek(0, io.SeekStart)
	require.NoError(t, err)
	_, err = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS,
		unix.F_SEAL_SEAL|unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_WRITE)
	require.NoError(t, err)
	require.Contains(t, run(t, "writable", writable), "not read-only")

	// A sealed manifest that names another composition does not become this
	// launch's composition.
	require.Contains(t,
		run(t, "other-composition", workerManifestFixture(t, workers+2)),
		"sealed manifest declares",
	)
	require.Contains(t, run(t, "mismatched-digest", workerManifestFixture(t, workers)),
		"profile_digest")
}

// Test_BootstrapPublisherV2Authority_BindsBlock12 verifies the real path: a fresh
// backing, an enrolled control plane and block 12 bound to its own assignment.
func Test_BootstrapPublisherV2Authority_BindsBlock12(t *testing.T) {
	runPublisherV2Authority(t, func(live *l3b.PublisherV2Authority) {
		// The bound domain, not a local flag, admits writes.
		require.True(t, live.Admitted())
	})
}

// Test_UpdateRealServerState_NameValidationOrder verifies that a direct update
// checks targets first and refuses a bad name before encoding or lookup.
func Test_UpdateRealServerState_NameValidationOrder(t *testing.T) {
	runPublisherV2Authority(t, func(owner *l3b.PublisherV2Authority) {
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
					Key:         &l3bpb.RealKey{DestinationAddress: []byte{10, 0, 0, 1}},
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
	})
}

// runPublisherV2Authority runs checks in an admitted writer with a ready reader
// and verifies that the cohort drains after the writer stops.
func runPublisherV2Authority(t *testing.T, run func(*l3b.PublisherV2Authority)) {
	t.Helper()
	const controlplaneMarker = "l3b-publisher-v2-authority-child"
	const dataplaneMarker = "l3b-publisher-v2-dataplane-child"
	launch, _, profile := publisherV2LaunchHandoff(t)

	switch os.Args[len(os.Args)-1] {
	case controlplaneMarker:
		_, childCfg, _ := publisherV2LaunchHandoff(t)
		live, err := l3b.BootstrapPublisherV2Authority(childCfg)
		require.NoError(t, err)
		require.NotNil(t, live)
		run(live)
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 bound\n")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
		require.NoError(t, err)
		require.NoError(t, live.Stop())
		require.NoError(t, live.Stop())
		return
	case dataplaneMarker:
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, participant.Close()) })
		require.NoError(t, participant.Enter(authority.PublisherV2DataplaneSlot, launch.Epoch, incarnation))
		// The live dataplane publishes this after its worker path starts; the
		// control plane refuses to admit without it.
		require.True(t, testutils.MarkPublisherV2Ready(participant, profile, backing.Fd(), launch.Epoch, incarnation, 1))
		require.NoError(t, backing.Close())
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 reader enrolled\n")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
		require.NoError(t, err)
		participant.Leave()
		return
	}

	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)

	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	executable, err := os.Executable()
	require.NoError(t, err)

	// The reader enrolls first: the writer refuses to admit a cohort whose
	// reader of the same epoch is absent.
	readerInput, readerRelease, err := os.Pipe()
	require.NoError(t, err)
	defer readerInput.Close()
	defer readerRelease.Close()
	readerReady, readerOutput, err := os.Pipe()
	require.NoError(t, err)
	defer readerReady.Close()
	defer readerOutput.Close()
	reader, err := owner.StartParticipant(
		int(authority.PublisherV2DataplaneSlot), executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", dataplaneMarker},
		[3]*os.File{readerInput, readerOutput, readerOutput},
	)
	if reader != nil {
		t.Cleanup(func() {
			_ = reader.Kill()
			_, _ = reader.Wait()
		})
	}
	require.NoError(t, err)
	readerWatchdog := time.AfterFunc(10*time.Second, func() { _ = reader.Kill() })
	defer readerWatchdog.Stop()
	require.NoError(t, readerOutput.Close())
	readerMarker, err := bufio.NewReader(readerReady).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b publisher v2 reader enrolled\n", readerMarker)

	input, release, err := os.Pipe()
	require.NoError(t, err)
	defer input.Close()
	defer release.Close()
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	process, err := owner.StartParticipantWithFiles(
		0, executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", controlplaneMarker},
		[3]*os.File{input, output, output},
		[]*os.File{workerManifestFixture(t, int(launch.Workers))},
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
	require.Equal(t, "l3b publisher v2 bound\n", marker)

	require.NoError(t, release.Close())
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
	require.NoError(t, readerRelease.Close())
	readerExit, err := reader.Wait()
	require.NoError(t, err)
	require.True(t, readerExit.Success())
	require.True(t, owner.FinishClose(launch.Epoch), "the stopped cohort left the epoch drained")
}

// Test_BootstrapPublisherV2Authority_RefusesWithGuest verifies that the two
// launch paths are mutually exclusive on the control-plane side.
func Test_BootstrapPublisherV2Authority_RefusesWithGuest(t *testing.T) {
	launch, cfg, _ := publisherV2LaunchHandoff(t)
	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)
	t.Setenv(authority.GuestInstanceEnv, "1")

	live, err := l3b.BootstrapPublisherV2Authority(cfg)
	require.Nil(t, live)
	require.ErrorContains(t, err, "mutually exclusive")
}

// Test_BootstrapGuestAuthority_RefusesWithV2Launch verifies the other direction:
// a v2 envelope is not read by the guest bootstrap.
func Test_BootstrapGuestAuthority_RefusesWithV2Launch(t *testing.T) {
	launch, _, _ := publisherV2LaunchHandoff(t)
	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)

	bootstrapped, err := l3b.BootstrapGuestAuthority()
	require.False(t, bootstrapped)
	require.ErrorContains(t, err, "mutually exclusive")
}

// Test_BootstrapPublisherV2Authority_RequiresTheReader verifies that the writer
// does not admit a cohort whose dataplane participant of the same epoch is absent.
func Test_BootstrapPublisherV2Authority_RequiresTheReader(t *testing.T) {
	const childMarker = "l3b-publisher-v2-no-reader-child"
	launch, _, profile := publisherV2LaunchHandoff(t)

	if os.Args[len(os.Args)-1] == childMarker {
		_, childCfg, _ := publisherV2LaunchHandoff(t)
		live, err := l3b.BootstrapPublisherV2Authority(childCfg)
		require.Nil(t, live)
		require.ErrorContains(t, err, "no enrolled dataplane participant")
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 reader required\n")
		require.NoError(t, err)
		return
	}

	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	executable, err := os.Executable()
	require.NoError(t, err)
	process, err := owner.StartParticipantWithFiles(
		0, executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", childMarker},
		[3]*os.File{os.Stdin, output, output},
		[]*os.File{workerManifestFixture(t, int(launch.Workers))},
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
	require.Equal(t, "l3b publisher v2 reader required\n", marker)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}

// Test_BootstrapPublisherV2Authority_RequiresTheReadyReader verifies that an
// enrolled but not started dataplane participant is not enough: registration is
// not readiness, so the writer does not admit.
func Test_BootstrapPublisherV2Authority_RequiresTheReadyReader(t *testing.T) {
	const readerMarker = "l3b-publisher-v2-unready-reader"
	const writerMarker = "l3b-publisher-v2-unready-writer"
	launch, _, profile := publisherV2LaunchHandoff(t)

	switch os.Args[len(os.Args)-1] {
	case readerMarker:
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, participant.Close()) })
		require.NoError(t, participant.Enter(authority.PublisherV2DataplaneSlot, launch.Epoch, incarnation))
		require.NoError(t, backing.Close())
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 reader enrolled only\n")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
		require.NoError(t, err)
		participant.Leave()
		return
	case writerMarker:
		_, childCfg, _ := publisherV2LaunchHandoff(t)
		live, err := l3b.BootstrapPublisherV2Authority(childCfg)
		require.Nil(t, live)
		require.ErrorContains(t, err, "no ready dataplane participant")
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 readiness required\n")
		require.NoError(t, err)
		return
	}

	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	executable, err := os.Executable()
	require.NoError(t, err)

	readerInput, readerRelease, err := os.Pipe()
	require.NoError(t, err)
	defer readerInput.Close()
	defer readerRelease.Close()
	readerReady, readerOutput, err := os.Pipe()
	require.NoError(t, err)
	defer readerReady.Close()
	defer readerOutput.Close()
	reader, err := owner.StartParticipant(
		int(authority.PublisherV2DataplaneSlot), executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", readerMarker},
		[3]*os.File{readerInput, readerOutput, readerOutput},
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
	require.NoError(t, readerOutput.Close())
	line, err := bufio.NewReader(readerReady).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b publisher v2 reader enrolled only\n", line)

	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	process, err := owner.StartParticipantWithFiles(
		0, executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", writerMarker},
		[3]*os.File{os.Stdin, output, output},
		[]*os.File{workerManifestFixture(t, int(launch.Workers))},
	)
	if process != nil {
		t.Cleanup(func() {
			_ = process.Kill()
			_, _ = process.Wait()
		})
	}
	require.NoError(t, err)
	writerWatchdog := time.AfterFunc(10*time.Second, func() { _ = process.Kill() })
	defer writerWatchdog.Stop()
	require.NoError(t, output.Close())
	marker, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b publisher v2 readiness required\n", marker)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
	require.NoError(t, readerRelease.Close())
	_, err = reader.Wait()
	require.NoError(t, err)
}
