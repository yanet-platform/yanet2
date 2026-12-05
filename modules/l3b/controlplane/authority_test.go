package l3b_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// Test_GuestBootstrap_ReleasesEnrollment verifies that the owner can close
// admission after bootstrap without first stopping the controlplane process.
func Test_GuestBootstrap_ReleasesEnrollment(t *testing.T) {
	const childMarker = "l3b-bootstrap-child"
	if os.Args[len(os.Args)-1] == childMarker {
		bootstrapped, err := l3b.BootstrapGuestAuthority()
		require.NoError(t, err)
		require.True(t, bootstrapped)
		_, err = os.Stdout.Write([]byte{authorityCutpoint})
		require.NoError(t, err)
		checkAuthorityCutpoint(t, os.Stdin)
		return
	}

	const instance = 7
	t.Setenv(authority.GuestInstanceEnv, strconv.FormatUint(instance, 10))
	profile, err := authority.NewGuestProfile(instance)
	require.NoError(t, err)
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	input, permit, err := os.Pipe()
	require.NoError(t, err)
	defer input.Close()
	defer permit.Close()
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	executable, err := os.Executable()
	require.NoError(t, err)
	process, err := owner.StartParticipant(authority.GuestControlplaneSlot, executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", childMarker},
		[3]*os.File{input, output, os.Stderr},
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
	checkAuthorityCutpoint(t, ready)
	require.True(t, owner.FinishClose(authority.GuestEpoch))
	_, err = permit.Write([]byte{authorityCutpoint})
	require.NoError(t, err)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success(), "%s", exit)
}

// Test_RootPublication_RetainsReaderGuard verifies that a root switch does not
// steal a guard held for its predecessor or accept a stale second switch.
func Test_RootPublication_RetainsReaderGuard(t *testing.T) {
	require.Zero(t, testutils.RootTransitionFailure(), "native root transition checkpoint")
}

// Test_InstanceAdmission_ReopensOnlyAfterSettlement checks that a held slot
// prevents settlement and an unproved outcome keeps the next epoch closed.
func Test_InstanceAdmission_ReopensOnlyAfterSettlement(t *testing.T) {
	require.Zero(t, testutils.InstanceAdmissionFailure(), "native instance admission checkpoint")
}

// Test_InstanceName_RetainsFullWidth verifies that native F01 names do not truncate.
func Test_InstanceName_RetainsFullWidth(t *testing.T) {
	for _, length := range []uint{0, 1, 79, 80, 255, 256} {
		require.True(t, testutils.CheckNativeName(length), "name length %d", length)
	}
}

// Test_InstanceProfile_RejectsInvalidCapacity verifies bounded region arithmetic.
func Test_InstanceProfile_RejectsInvalidCapacity(t *testing.T) {
	require.True(t, testutils.CheckInvalidInstanceCapacity())
}

// Test_InstanceProfile_BindsPoolExtents verifies exact attachment to a fresh pool.
func Test_InstanceProfile_BindsPoolExtents(t *testing.T) {
	require.Zero(t, testutils.ProfiledPoolFailure(), "native pool bootstrap checkpoint")
}

// Test_InstanceAdmission_ReplacementAttachesAfterSettlement exercises fresh
// participants while the same owner retains the mapping and descriptor.
func Test_InstanceAdmission_ReplacementAttachesAfterSettlement(t *testing.T) {
	const childMarker = "l3b-retained-instance-child"
	if len(os.Args) >= 3 && os.Args[len(os.Args)-2] == childMarker {
		role := os.Args[len(os.Args)-1]
		file, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, file.Close()) })
		flags, err := unix.FcntlInt(file.Fd(), unix.F_GETFD, 0)
		require.NoError(t, err)
		require.NotZero(t, flags&unix.FD_CLOEXEC)
		switch role {
		case "initial":
			require.Zero(t, testutils.CheckRetainedInstance(file.Fd(), false, 1, 0, 42))
		case "closed", "wrong-profile":
			require.EqualValues(t, 1, testutils.CheckRetainedInstance(file.Fd(), role == "wrong-profile", 2, 1, 44))
		case "replacement":
			require.EqualValues(t, 2, testutils.CheckRetainedInstance(file.Fd(), false, 1, 1, 44))
			require.Zero(t, testutils.CheckRetainedInstance(file.Fd(), false, 2, 1, 44))
		default:
			t.Fatalf("unexpected child role %q", role)
		}
		fmt.Printf("instance child checked: %s\n", role)
		return
	}

	instance := testutils.NewRetainedInstance()
	require.NotNil(t, instance)
	t.Cleanup(func() { require.NoError(t, instance.Close()) })
	executable, err := os.Executable()
	require.NoError(t, err)
	roster := authority.NewProcessRoster(4)
	t.Cleanup(roster.Abandon)
	launchSlot := 0
	run := func(role string) {
		log, err := os.Create(filepath.Join(t.TempDir(), "child.log"))
		require.NoError(t, err)
		defer log.Close()
		arguments := []string{executable, "-test.run=^" + t.Name() + "$", "--", childMarker, role}
		process, err := roster.StartWithBacking(launchSlot, executable, arguments, [3]*os.File{nil, log, log}, instance.File)
		if err != nil && process != nil {
			_ = process.Kill()
			_, _ = process.Wait()
		}
		require.NoError(t, err, "%s", role)
		launchSlot++
		watchdog := time.AfterFunc(10*time.Second, func() { _ = process.Kill() })
		defer watchdog.Stop()
		exit, err := process.Wait()
		require.NoError(t, err)
		output, err := os.ReadFile(log.Name())
		require.NoError(t, err)
		require.True(t, exit.Success(), "%s: %s", role, output)
		require.Contains(t, string(output), "instance child checked: "+role+"\n")
	}
	run("initial")
	require.True(t, instance.FinishClose())
	run("closed")
	require.True(t, instance.SettleAndReopen())
	run("wrong-profile")
	run("replacement")
	require.NoError(t, roster.ProveExit())
}

// Test_RootPublication_ClassifiesIntent verifies that the protected root
// establishes acceptance only with exact candidate and predecessor provenance.
func Test_RootPublication_ClassifiesIntent(t *testing.T) {
	require.Zero(t, testutils.RootIntentClassificationFailure(), "native root intent checkpoint")
}

// Test_Catalogue_RequiresProtectedTypedRows verifies that a published catalogue
// only exposes typed structural references inside the protected allocation.
func Test_Catalogue_RequiresProtectedTypedRows(t *testing.T) {
	require.Zero(t, testutils.CatalogueFailure(), "native catalogue checkpoint")
}

// Test_Catalogue_UnacceptedIntentKeepsPredecessor verifies that READY alone
// cannot authorize retirement of the still-current catalogue.
func Test_Catalogue_UnacceptedIntentKeepsPredecessor(t *testing.T) {
	require.Zero(t, testutils.UnacceptedCatalogueFailure(), "unaccepted catalogue checkpoint")
}

// Test_Catalogue_UnsealedIntentReleasesUnusedClaims verifies that recovery
// does not depend on payload writes or a fully sealed intent before READY.
func Test_Catalogue_UnsealedIntentReleasesUnusedClaims(t *testing.T) {
	t.Run("preparing", func(t *testing.T) {
		require.Zero(t, testutils.UnsealedCatalogueFailure(false), "preparing catalogue checkpoint")
	})
	t.Run("sealing", func(t *testing.T) {
		require.Zero(t, testutils.UnsealedCatalogueFailure(true), "sealing catalogue checkpoint")
	})
}

// Test_LayoutAttachment_ValidatesMapping verifies that a ready phase only
// exposes handles from an exact, non-overlapping and aligned instance layout.
func Test_LayoutAttachment_ValidatesMapping(t *testing.T) {
	require.Zero(t, testutils.LayoutValidationFailure(), "native layout validation checkpoint")
}

// Test_AllocationReference_RejectsReissuedLocation verifies that reusing a
// detached offset with a fresh identity cannot validate an old reference.
func Test_AllocationReference_RejectsReissuedLocation(t *testing.T) {
	require.True(t, testutils.AllocationReferenceMatchesIdentity())
}

// Test_PoolRetirement_RefusesReleaseWhileGuarded verifies that a detached
// block stays claimed until its reader releases the guard.
func Test_PoolRetirement_RefusesReleaseWhileGuarded(t *testing.T) {
	require.Zero(t, testutils.PoolRetirementFailure(), "native pool retirement checkpoint")
}

// Test_AllocationIdentity_ExhaustionDoesNotWrap verifies that issued identities
// cannot be reused when the high-water mark reaches its limit.
func Test_AllocationIdentity_ExhaustionDoesNotWrap(t *testing.T) {
	require.True(t, testutils.AllocationIdentityRangesDoNotWrap())
}

// Test_LayoutAttachment_SurvivesPublisherExit verifies that a new process
// can independently map the same storage and acquire the published root.
func Test_LayoutAttachment_SurvivesPublisherExit(t *testing.T) {
	const roleEnv = "YANET_TEST_L3B_SHARED_ROOT_ROLE"
	value := uint64(0xdecafbad12345678)
	bytes := os.Getpagesize()
	if role := os.Getenv(roleEnv); role != "" {
		storage := os.NewFile(3, "l3b-test-mapping")
		require.NotNil(t, storage)
		t.Cleanup(func() { require.NoError(t, storage.Close()) })
		fd := int(storage.Fd())
		switch role {
		case "publish":
			require.True(t, testutils.PublishSharedRoot(fd, bytes, value, false))
		case "read":
			require.True(t, testutils.AttachSharedRoot(fd, bytes, &value))
			require.False(t, testutils.PublishSharedRoot(fd, bytes, value+1, false), "surviving layout must not be reinitialized")
			require.True(t, testutils.AttachSharedRoot(fd, bytes, &value))
		case "stop-before-ready":
			require.True(t, testutils.PublishSharedRoot(fd, bytes, value, true))
			waitAtAuthorityCutpoint(t)
		case "reject-incomplete":
			require.False(t, testutils.AttachSharedRoot(fd, bytes, nil))
			require.False(t, testutils.PublishSharedRoot(fd, bytes, value, false))
		default:
			t.Fatalf("unknown subprocess role %q", role)
		}
		return
	}

	executable, err := os.Executable()
	require.NoError(t, err)
	for _, roles := range [][2]string{{"publish", "read"}, {"stop-before-ready", "reject-incomplete"}} {
		t.Run(roles[0], func(t *testing.T) {
			fd, err := testutils.CreateBacking(bytes)
			require.NoError(t, err)
			storage := os.NewFile(uintptr(fd), "l3b-instance")
			t.Cleanup(func() { require.NoError(t, storage.Close()) })
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			for _, role := range roles {
				command := exec.CommandContext(ctx, executable, "-test.run=^Test_LayoutAttachment_SurvivesPublisherExit$")
				command.Env = append(os.Environ(), roleEnv+"="+role)
				command.ExtraFiles = []*os.File{storage}
				if role == "stop-before-ready" {
					interruptAuthorityChild(t, command, nil)
					continue
				}
				output, err := command.CombinedOutput()
				require.NoError(t, err, "%s: %s", role, output)
			}
		})
	}
}

// Test_RootPublication_ClassifiesInterruptedIntent verifies that a new process
// distinguishes sealed intent before CAS from accepted intent after CAS.
func Test_RootPublication_ClassifiesInterruptedIntent(t *testing.T) {
	const roleEnv = "YANET_TEST_L3B_INTENT_ROLE"
	bytes := os.Getpagesize()
	if role := os.Getenv(roleEnv); role != "" {
		storage := os.NewFile(3, "l3b-test-mapping")
		require.NotNil(t, storage)
		t.Cleanup(func() { require.NoError(t, storage.Close()) })
		fd := int(storage.Fd())
		switch role {
		case "before-cas", "after-cas":
			require.True(t, testutils.PrepareSharedIntent(fd, bytes, role == "after-cas"))
			waitAtAuthorityCutpoint(t)
		case "not-accepted", "accepted":
			require.True(t, testutils.CheckSharedIntent(fd, bytes, role == "accepted"))
		default:
			t.Fatalf("unknown subprocess role %q", role)
		}
		return
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, roles := range [][2]string{{"before-cas", "not-accepted"}, {"after-cas", "accepted"}} {
		t.Run(roles[0], func(t *testing.T) {
			fd, err := testutils.CreateBacking(bytes)
			require.NoError(t, err)
			storage := os.NewFile(uintptr(fd), "l3b-intent")
			t.Cleanup(func() { require.NoError(t, storage.Close()) })
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			child := func(role string) *exec.Cmd {
				command := exec.CommandContext(ctx, executable, "-test.run=^Test_RootPublication_ClassifiesInterruptedIntent$")
				command.Env = append(os.Environ(), roleEnv+"="+role)
				command.ExtraFiles = []*os.File{storage}
				return command
			}
			interruptAuthorityChild(t, child(roles[0]), nil)
			output, err := child(roles[1]).CombinedOutput()
			require.NoError(t, err, "%s: %s", roles[1], output)
		})
	}
}

// Test_Catalogue_ReleasesReservationAfterInterruptedPreparation verifies that
// the retained owner can release an unused claim after the writer cannot resume.
func Test_Catalogue_ReleasesReservationAfterInterruptedPreparation(t *testing.T) {
	testInterruptedCatalogue(t, false)
}

// Test_Catalogue_ReleasesRemainingReservationAfterInterruptedSettlement
// verifies that retry releases the remaining claim after a helper dies.
func Test_Catalogue_ReleasesRemainingReservationAfterInterruptedSettlement(t *testing.T) {
	testInterruptedCatalogue(t, true)
}

func testInterruptedCatalogue(t *testing.T, partialRelease bool) {
	t.Helper()
	const incarnationEnv = "YANET_TEST_L3B_UNSEALED_INCARNATION"
	if raw := os.Getenv(incarnationEnv); raw != "" {
		incarnation, err := strconv.ParseUint(raw, 10, 64)
		require.NoError(t, err)
		backing := os.NewFile(3, "l3b-unsealed-catalogue")
		require.NotNil(t, backing)
		defer backing.Close()
		if partialRelease {
			release := testutils.PreparePartialRelease(backing.Fd(), incarnation)
			require.NotNil(t, release)
			_, err := os.Stdout.Write([]byte{authorityCutpoint})
			require.NoError(t, err)
			checkAuthorityCutpoint(t, os.Stdin)
			require.True(t, release(), "first exact release after delegation")
		} else {
			require.True(t, testutils.PrepareUnsealedCatalogue(backing.Fd(), incarnation))
		}
		waitAtAuthorityCutpoint(t)
		return
	}
	fixture := testutils.NewUnsealedCatalogue()
	require.NotNil(t, fixture)
	t.Cleanup(func() { require.NoError(t, fixture.Close()) })
	require.NotZero(t, fixture.Incarnation)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	executable, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$")
	child.Env = append(os.Environ(), incarnationEnv+"="+strconv.FormatUint(fixture.Incarnation, 10))
	child.ExtraFiles = []*os.File{fixture.File}
	input, permit, err := os.Pipe()
	require.NoError(t, err)
	defer input.Close()
	defer permit.Close()
	child.Stdin = input
	interruptAuthorityChild(t, child, func(output io.Reader) {
		if !partialRelease {
			require.False(t, fixture.FinishClose(), "live writer prevents drainage")
			return
		}
		require.True(t, fixture.FinishClose(), "helper ended writer enrollment")
		_, err := permit.Write([]byte{authorityCutpoint})
		require.NoError(t, err)
		checkAuthorityCutpoint(t, output)
	})
	require.Zero(t, fixture.Recover(partialRelease), "recover the exact unsealed claims")
}

const authorityCutpoint = 'I'

func waitAtAuthorityCutpoint(t *testing.T) {
	t.Helper()
	_, err := os.Stdout.Write([]byte{authorityCutpoint})
	require.NoError(t, err)
	for {
		_ = unix.Pause()
	}
}

func checkAuthorityCutpoint(t *testing.T, marker io.Reader) {
	t.Helper()
	var phase [1]byte
	_, err := io.ReadFull(marker, phase[:])
	require.NoError(t, err)
	require.Equal(t, byte(authorityCutpoint), phase[0])
}

func interruptAuthorityChild(t *testing.T, command *exec.Cmd, atCut func(io.Reader)) {
	t.Helper()
	pidfd := -1
	command.SysProcAttr = &syscall.SysProcAttr{PidFD: &pidfd}
	output, err := command.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, command.Start())
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
		if pidfd >= 0 {
			require.NoError(t, unix.Close(pidfd))
		}
	})
	require.GreaterOrEqual(t, pidfd, 0, "test requires the exact pidfd from process creation")
	checkAuthorityCutpoint(t, output)
	if atCut != nil {
		atCut(output)
	}
	events := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
	ready, err := unix.Poll(events, 0)
	require.NoError(t, err)
	require.Zero(t, ready, "publisher must still be alive at the cut point")
	require.NoError(t, unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0))
	var info unix.Siginfo
	for {
		err = unix.Waitid(unix.P_PIDFD, pidfd, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			break
		}
	}
	require.NoError(t, err)
	var exit *exec.ExitError
	require.ErrorAs(t, command.Wait(), &exit)
	require.Equal(t, syscall.SIGKILL, exit.ProcessState.Sys().(syscall.WaitStatus).Signal())
}

// Test_LayoutAttachment_RequiresExactSealedBacking verifies that matching
// requested lengths alone cannot authorize shared storage that can shrink.
func Test_LayoutAttachment_RequiresExactSealedBacking(t *testing.T) {
	bytes := os.Getpagesize()
	fd, err := testutils.CreateBacking(bytes)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
	require.ErrorIs(t, unix.Ftruncate(fd, 0), unix.EPERM)
	require.ErrorIs(t, unix.Ftruncate(fd, 2*int64(bytes)), unix.EPERM)
	require.True(t, testutils.PublishSharedRoot(fd, bytes, 42, false))
	require.True(t, testutils.AttachSharedRoot(fd, bytes, nil))
	require.False(t, testutils.AttachSharedRoot(fd, bytes*2, nil))
	plain, err := os.CreateTemp(t.TempDir(), "l3b-unsealed")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plain.Close()) })
	require.NoError(t, plain.Truncate(int64(bytes)))
	require.False(t, testutils.PublishSharedRoot(int(plain.Fd()), bytes, 42, false))
}

// Test_Enrollment_DrainRequiresLeave verifies that closing admission is not
// enough to declare a domain drained while a participant may still write.
func Test_Enrollment_DrainRequiresLeave(t *testing.T) {
	require.True(t, testutils.EnrollmentDrain())
}

// Test_Enrollment_RejectsLateEntry verifies that a participant delayed past
// a closed roster scan cannot act on its old observation of an open epoch.
func Test_Enrollment_RejectsLateEntry(t *testing.T) {
	require.True(t, testutils.EnrollmentLateEntry())
}
