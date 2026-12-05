package framework

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework/guest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

type testAddress string

// Network identifies the in-memory connection used by the monitor fixture.
func (m testAddress) Network() string { return "test" }

// String names the endpoint used by the monitor fixture.
func (m testAddress) String() string { return string(m) }

// pausedStderr holds reads until the test releases them.
type pausedStderr struct {
	io.ReadCloser
	release <-chan struct{}
}

// Read leaves the child's diagnostics unread until the barrier opens.
func (m *pausedStderr) Read(buffer []byte) (int, error) {
	<-m.release
	return m.ReadCloser.Read(buffer)
}

// Test_QEMUManager_SuperviseProcess_PreservesFinalStderr verifies that process
// completion waits for the full diagnostic tail even when its reader is paused.
func Test_QEMUManager_SuperviseProcess_PreservesFinalStderr(t *testing.T) {
	cases := []struct {
		name       string
		script     string
		forceStop  bool
		wantStatus string
	}{
		{name: "normal exit", script: "printf 'first diagnostic\\nlast diagnostic' >&2", wantStatus: "exit code 0"},
		{name: "startup error", script: "printf 'first diagnostic\\nlast diagnostic' >&2; exit 17", wantStatus: "exit code 17"},
		{name: "forced stop", script: "printf 'first diagnostic\\nlast diagnostic' >&2; printf r; read ignored", forceStop: true, wantStatus: "killed by signal 9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			core, observed := observer.New(zap.DebugLevel)
			manager := &QEMUManager{
				WorkDir:   t.TempDir(),
				Command:   exec.CommandContext(t.Context(), "sh", "-c", tc.script),
				forceStop: true,
				log:       zap.New(core).Sugar(),
			}
			// The stop path signals through the launch handle, so this
			// manager must be armed exactly like a real QEMU launch. The
			// handle belongs to the test, not to Go's internal process
			// state, so release it even in the cases that never call Stop;
			// releasePidfd is idempotent, so the forced-stop overlap is
			// safe.
			manager.armPidfdAtLaunch(manager.Command)
			t.Cleanup(func() { manager.releasePidfd() })
			stderr, err := manager.Command.StderrPipe()
			require.NoError(t, err)
			logPath := filepath.Join(manager.WorkDir, "qemu-output.log")
			logWriter, err := os.Create(logPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = logWriter.Close() })

			var written io.ReadCloser
			if tc.forceStop {
				input, err := manager.Command.StdinPipe()
				require.NoError(t, err)
				t.Cleanup(func() { _ = input.Close() })
				written, err = manager.Command.StdoutPipe()
				require.NoError(t, err)
			}
			require.NoError(t, manager.Command.Start())
			t.Cleanup(func() { _ = manager.Command.Process.Kill() })
			if tc.forceStop {
				// The child acknowledges the write before it can be killed.
				_, err := io.ReadFull(written, make([]byte, 1))
				require.NoError(t, err)
			}

			synctest.Test(t, func(t *testing.T) {
				manager.processExit = make(chan struct{})
				release := make(chan struct{})
				reader := &pausedStderr{ReadCloser: stderr, release: release}
				manager.processSupervisor.Go(func() { manager.superviseProcess(manager.Command, reader, logWriter, manager.processExit) })
				var stopping errgroup.Group
				open := sync.OnceFunc(func() { close(release) })
				t.Cleanup(func() {
					open()
					_ = manager.Command.Process.Kill()
					manager.processSupervisor.Wait()
					_ = stopping.Wait()
				})
				if tc.forceStop {
					// Terminate before waiting: the external child must not
					// depend on the bubble advancing to its next action.
					stopping.Go(manager.Stop)
				}
				synctest.Wait()
				prematureExit := false
				select {
				case <-manager.processExit:
					prematureExit = true
				default:
				}
				open()
				synctest.Wait()
				require.False(t, prematureExit, "process completion was published before stderr was read")
				select {
				case <-manager.processExit:
				default:
					t.Fatal("process completion was not published after stderr was read")
				}

				if tc.forceStop {
					require.NoError(t, stopping.Wait())
				} else {
					err := manager.WaitForReady(time.Second)
					require.ErrorContains(t, err, tc.wantStatus)
					require.ErrorContains(t, err, "first diagnostic")
					require.ErrorContains(t, err, "last diagnostic")
				}
				require.Contains(t, manager.processExitMsg, tc.wantStatus)
				require.Equal(t, 1, observed.FilterMessage("QEMU stderr: first diagnostic").Len())
				require.Equal(t, 1, observed.FilterMessage("QEMU stderr: last diagnostic").Len())
				require.Zero(t, observed.FilterLevelExact(zap.ErrorLevel).Len())
				_, err = logWriter.WriteString("after completion")
				require.ErrorIs(t, err, os.ErrClosed)
			})
		})
	}
}

// Test_QEMUManager_AttachSerial_ReleaseWaitsForFreshPrompt verifies that an
// immediate interactive detach cannot race the next framed command.
func Test_QEMUManager_AttachSerial_ReleaseWaitsForFreshPrompt(t *testing.T) {
	manager, err := newQEMUManager("serial-release", "unused", zap.NewNop().Sugar(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		manager.stopSerialReader()
		require.NoError(t, os.RemoveAll(manager.WorkDir))
	})

	listener, err := net.Listen("unix", manager.SerialPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	_, release, err := manager.AttachSerial()
	require.NoError(t, err)
	attached, err := listener.Accept()
	require.NoError(t, err)
	require.NoError(t, attached.Close())

	releaseDone := make(chan error, 1)
	var tasks sync.WaitGroup
	t.Cleanup(tasks.Wait)
	tasks.Go(func() { releaseDone <- release() })
	restored, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })

	select {
	case err := <-releaseDone:
		t.Fatalf("release returned before a fresh prompt: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	require.NoError(t, restored.SetReadDeadline(time.Now().Add(time.Second)))
	poke := make([]byte, 1)
	_, err = io.ReadFull(restored, poke)
	require.NoError(t, err)
	require.Equal(t, []byte{'\n'}, poke)
	require.NoError(t, restored.SetReadDeadline(time.Time{}))
	_, err = restored.Write([]byte(shellPromptMarker))
	require.NoError(t, err)

	select {
	case err := <-releaseDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("release did not return after the fresh prompt")
	}
}

// qemuCmdline returns a representative argv slice for pgrep -f to scan. The
// fake runner pretends pgrep appended the matching PID line; the test only
// exercises the pattern, not pgrep itself.
func qemuCmdline(vmName string) string {
	return "12345 qemu-system-x86_64 -name " + vmName +
		" -smp 2 -m 1G -enable-kvm"
}

// pgrepCmdlineForSelfMatch reproduces the argv pgrep builds when invoking
// itself, so we can verify the [q]emu-system-x86_64 opening class prevents
// pgrep from matching its own command line.
func pgrepCmdlineForSelfMatch(vmName string) string {
	// The first argv element has its first byte replaced so the pattern
	// cannot match it via the [q]emu-system-x86_64 anchor.
	return "99999 /usr/bin/pgrep -f " +
		"[q]emu-system-x86_64.*[[:space:]]-name[[:space:]]+" + vmName +
		"([[:space:]]|$)"
}

// findPid reports whether pattern (a Go regexp) finds a match in cmdline.
// We approximate pgrep's POSIX ERE matching with Go's regexp package, which
// supports the same [[:space:]] class and basic quantifiers used by the
// production pattern.
func findPid(t *testing.T, pattern, cmdline string) bool {
	t.Helper()
	matched, err := regexpMatch(pattern, cmdline)
	require.NoError(t, err)
	return matched
}

// verifies that the built pattern matches a running qemu argv for the same
// VM name.
func Test_ExistingVMPattern_DetectsRealQEMU(t *testing.T) {
	const vmName = "yanet-test-vm-suite"
	pattern := existingVMPattern(vmName)

	require.True(
		t,
		findPid(t, pattern, qemuCmdline(vmName)),
		"pattern must match a real qemu-system-x86_64 argv containing -name <vm>",
	)
}

// verifies that a qemu started for a different VM name never matches.
func Test_ExistingVMPattern_RejectsOtherQEMU(t *testing.T) {
	const vmName = "yanet-test-vm-suite"
	pattern := existingVMPattern(vmName)

	require.False(
		t,
		findPid(t, pattern, "12345 qemu-system-x86_64 -name other-vm -smp 2"),
		"pattern must not match a qemu running a different VM",
	)
}

// verifies that the trailing boundary rejects longer VM names that merely
// contain this one.
func Test_ExistingVMPattern_RejectsSimilarName(t *testing.T) {
	const vmName = "yanet-test-vm-suite"
	pattern := existingVMPattern(vmName)

	require.False(
		t,
		findPid(t, pattern, qemuCmdline("yanet-test-vm-suite-other")),
		"trailing boundary must stop shorter-name matches on longer names",
	)
}

// verifies that the bracketed first token keeps pgrep from matching its
// own argv.
func Test_ExistingVMPattern_RejectsPgrepSelf(t *testing.T) {
	const vmName = "yanet-test-vm-suite"
	pattern := existingVMPattern(vmName)

	// The [q]emu-system-x86_64 opening class defeats pgrep's own argv match.
	// pgrep's first argv token is /usr/bin/pgrep, which never starts with 'q'.
	require.False(
		t,
		findPid(t, pattern, pgrepCmdlineForSelfMatch(vmName)),
		"pattern must not match pgrep's own argv when its command line includes the VM name",
	)
}

// verifies that an empty pgrep result reads as no conflict.
func Test_CheckForExistingVMRun_EmptyOutputIsOK(t *testing.T) {
	q := &QEMUManager{
		Name: "main",
		log:  zap.NewNop().Sugar(),
	}
	err := checkForExistingVMRun(
		q, "yanet-test-vm-suite", func(string) (string, error) {
			return "", nil
		},
	)
	require.NoError(t, err, "an empty pgrep result must mean no conflict")
}

// verifies that a non-empty pgrep result fails the check naming the VM.
func Test_CheckForExistingVMRun_PopulatedOutputIsError(t *testing.T) {
	q := &QEMUManager{
		Name: "main",
		log:  zap.NewNop().Sugar(),
	}
	err := checkForExistingVMRun(
		q,
		"yanet-test-vm-suite",
		func(string) (string, error) {
			return "12345 qemu-system-x86_64 -name yanet-test-vm-suite", nil
		},
	)
	require.Error(t, err, "non-empty pgrep result must surface as an error")
	require.True(
		t,
		strings.Contains(err.Error(), "yanet-test-vm-suite"),
		"error must mention the conflicting VM name",
	)
}

// verifies that a failing pgrep (missing binary on the host, unexpected
// exit status) surfaces as an error instead of silently passing the
// duplicate-VM check.
func Test_CheckForExistingVMRun_RunnerErrorIsPropagated(t *testing.T) {
	q := &QEMUManager{
		Name: "main",
		log:  zap.NewNop().Sugar(),
	}
	err := checkForExistingVMRun(
		q,
		"yanet-test-vm-suite",
		func(string) (string, error) {
			return "", errors.New("exec: pgrep: executable file not found")
		},
	)
	require.Error(
		t, err, "a pgrep failure must not be treated as no conflict",
	)
	require.True(
		t,
		strings.Contains(err.Error(), "cannot check for existing VM"),
		"error must state which check failed",
	)
	require.True(
		t,
		strings.Contains(err.Error(), "executable file not found"),
		"underlying pgrep error must be wrapped, not swallowed",
	)
}

// verifies that an existing path without read-write device access disables KVM.
func Test_KVMDeviceAccessible_ReadWriteAccessRequired(t *testing.T) {
	require.False(t, isKVMDeviceAccessible(t.TempDir()))
}

// verifies that a path openable for reading and writing enables KVM.
func Test_KVMDeviceAccessible_ReadWriteAccessAvailable(t *testing.T) {
	device, err := os.CreateTemp(t.TempDir(), "kvm-device-")
	require.NoError(t, err)
	require.NoError(t, device.Close())

	require.True(t, isKVMDeviceAccessible(device.Name()))
}

func TestNewQEMUManagerUsesProvidedProjectRoot(t *testing.T) {
	root := t.TempDir()
	manager, err := newQEMUManager("root-test", "image.qcow2", zap.NewNop().Sugar(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Stop() })

	if manager.ProjectDir != root {
		t.Fatalf("project directory = %q, want %q", manager.ProjectDir, root)
	}
	if manager.BuildDir != filepath.Join(root, "build") {
		t.Fatalf("build directory = %q, want %q", manager.BuildDir, filepath.Join(root, "build"))
	}
	if manager.TargetDir != filepath.Join(root, "target") {
		t.Fatalf("target directory = %q, want %q", manager.TargetDir, filepath.Join(root, "target"))
	}
}

// Test_QEMUManager_ConfigureSSHHostForward_RequiredFailuresPropagate verifies
// that every required monitor and parsing failure aborts startup.
func Test_QEMUManager_ConfigureSSHHostForward_RequiredFailuresPropagate(t *testing.T) {
	monitorErr := errors.New("monitor unavailable")
	testCases := []struct {
		name      string
		responses map[string]string
		errors    map[string]error
		contains  string
	}{
		{
			name:     "monitor add fails",
			errors:   map[string]error{"hostfwd_add net0 tcp:127.0.0.1:0-:22": monitorErr},
			contains: "add SSH host forward",
		},
		{
			name:      "monitor add returns error",
			responses: map[string]string{"hostfwd_add net0 tcp:127.0.0.1:0-:22": "Could not set up host forwarding rule"},
			contains:  "Could not set up host forwarding rule",
		},
		{
			name:     "monitor query fails",
			errors:   map[string]error{"info usernet": monitorErr},
			contains: "query SSH host forward",
		},
		{
			name:      "monitor reply cannot be parsed",
			responses: map[string]string{"info usernet": "no forwards"},
			contains:  "parse SSH host forward",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			manager := &QEMUManager{log: zap.NewNop().Sugar()}
			err := manager.configureSSHHostForward(true, func(command string) (string, error) {
				return testCase.responses[command], testCase.errors[command]
			})
			require.Error(t, err)
			require.ErrorContains(t, err, "required SSH forwarding failed")
			require.ErrorContains(t, err, testCase.contains)
			if len(testCase.errors) > 0 {
				require.ErrorIs(t, err, monitorErr)
			}
		})
	}
}

// Test_QEMUManager_ConfigureSSHHostForward_DebugFailureIsWarningOnly verifies
// that keep-alive debugging remains usable when its optional forward fails.
func Test_QEMUManager_ConfigureSSHHostForward_DebugFailureIsWarningOnly(t *testing.T) {
	manager := &QEMUManager{log: zap.NewNop().Sugar()}
	require.NoError(t, manager.configureSSHHostForward(false, func(string) (string, error) {
		return "", errors.New("monitor unavailable")
	}))
	require.Zero(t, manager.SSHPort())
}

// Test_QEMUManager_ConfigureSSHHostForward_SuccessRecordsPort verifies that a
// parsed monitor forward is exposed to SSH clients.
func Test_QEMUManager_ConfigureSSHHostForward_SuccessRecordsPort(t *testing.T) {
	manager := &QEMUManager{log: zap.NewNop().Sugar()}
	require.NoError(t, manager.configureSSHHostForward(true, func(command string) (string, error) {
		if command == "info usernet" {
			return "TCP[HOST_FORWARD] 12 127.0.0.1 43007 10.0.2.15 22 0 0", nil
		}
		return "", nil
	}))
	require.Equal(t, 43007, manager.SSHPort())
}

// Test_QEMUManager_ParseUsernetSSHPort_RejectsUnrelatedRows verifies that only
// the requested loopback forward to guest port 22 is selected.
func Test_QEMUManager_ParseUsernetSSHPort_RejectsUnrelatedRows(t *testing.T) {
	rows := []string{
		"TCP[LISTEN] 12 127.0.0.1 43007 10.0.2.15 22 0 0",
		"TCP[HOST_FORWARD] 12 0.0.0.0 43007 10.0.2.15 22 0 0",
		"TCP[HOST_FORWARD] 12 127.0.0.1 0 10.0.2.15 22 0 0",
		"TCP[HOST_FORWARD] 12 127.0.0.1 65536 10.0.2.15 22 0 0",
	}
	for _, row := range rows {
		t.Run(row, func(t *testing.T) {
			_, err := parseUsernetSSHPort(row)
			require.Error(t, err)
		})
	}
}

// Test_QEMUManager_Start_EarlyFailureClearsStaleSSHPort verifies that reused
// managers never expose forwarding state from an earlier start.
func Test_QEMUManager_Start_EarlyFailureClearsStaleSSHPort(t *testing.T) {
	manager := &QEMUManager{
		Name:      "stale-port-test",
		ImagePath: filepath.Join(t.TempDir(), "missing.qcow2"),
		sshPort:   43007,
		log:       zap.NewNop().Sugar(),
	}

	_, err := manager.Start()
	require.Error(t, err)
	require.Zero(t, manager.SSHPort())
}

// Test_QEMUManager_StopAfterStartupError_RestoresForceStop verifies that
// cleanup-only termination does not alter later keep-alive behavior.
func Test_QEMUManager_StopAfterStartupError_RestoresForceStop(t *testing.T) {
	for _, forceStop := range []bool{false, true} {
		manager := &QEMUManager{
			WorkDir:   t.TempDir(),
			forceStop: forceStop,
			log:       zap.NewNop().Sugar(),
		}
		startErr := errors.New("forwarding failed")

		err := manager.stopAfterStartupError(startErr)

		require.ErrorIs(t, err, startErr)
		require.Equal(t, forceStop, manager.forceStop)
	}
}

// Test_QEMUManager_PidfdLifecycle verifies the owner-safe process handle on a
// real child: the kernel hands the pidfd over at fork, the poll reports no
// exit while the child lives and an exit after the signalled death, and the
// handle releases exactly once.
func Test_QEMUManager_PidfdLifecycle(t *testing.T) {
	manager := &QEMUManager{
		Command: exec.CommandContext(t.Context(), "sleep", "300"),
		log:     zap.NewNop().Sugar(),
	}
	manager.armPidfdAtLaunch(manager.Command)
	require.NoError(t, manager.Command.Start())
	t.Cleanup(func() {
		_ = manager.Command.Process.Kill()
		_, _ = manager.Command.Process.Wait()
	})

	require.True(t, manager.pidfdCaptured(), "the launch must hold the kernel handle")
	exited, err := manager.pidfdExited()
	require.NoError(t, err)
	require.False(t, exited, "a live child must not report an exit")

	require.NoError(t, manager.signalPidfd(unix.SIGKILL))
	waitErr := manager.Command.Wait()
	require.Contains(
		t,
		classifyProcessExit(manager.Command, waitErr),
		"killed by signal 9",
		"the signal must reach exactly the forked identity",
	)
	exited, err = manager.pidfdExited()
	require.NoError(t, err)
	require.True(t, exited, "the signalled child must report an exit")

	manager.releasePidfd()
	require.False(t, manager.pidfdCaptured(), "the handle must release exactly once")
}

// Test_QEMUManager_StopSignalsThroughPidfd verifies the stop path on a real
// child: the supervisor's terminal wait classifies the signal death, and
// Stop releases the launch handle only after that wait. The routing proof
// itself lives in Test_QEMUManager_PidfdLifecycle, which signals through
// the handle directly; this test cannot discriminate the handle path from
// a direct-child kill, because both reach the same un-reaped fork identity.
func Test_QEMUManager_StopSignalsThroughPidfd(t *testing.T) {
	manager := &QEMUManager{
		WorkDir:   t.TempDir(),
		Command:   exec.CommandContext(t.Context(), "sleep", "300"),
		forceStop: true,
		log:       zap.NewNop().Sugar(),
	}
	stderr, err := manager.Command.StderrPipe()
	require.NoError(t, err)
	logPath := filepath.Join(manager.WorkDir, "qemu-output.log")
	logWriter, err := os.Create(logPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logWriter.Close() })

	manager.armPidfdAtLaunch(manager.Command)
	require.NoError(t, manager.Command.Start())
	t.Cleanup(func() {
		_ = manager.Command.Process.Kill()
		_, _ = manager.Command.Process.Wait()
	})

	manager.processExit = make(chan struct{})
	manager.processSupervisor.Go(func() { manager.superviseProcess(manager.Command, stderr, logWriter, manager.processExit) })

	require.NoError(t, manager.Stop())
	require.Contains(t, manager.processExitMsg, "killed by signal 9")
	require.False(t, manager.pidfdCaptured(), "Stop must release the launch handle after the terminal wait")
}

// Test_QEMUManager_PidfdRequiresHandle verifies the fail-closed rule at unit
// level: without the kernel handle there is no signal path and no exit
// verdict, only errors, never a numeric-PID fallback.
func Test_QEMUManager_PidfdRequiresHandle(t *testing.T) {
	// A zero-value manager holds no handle: the same construction shape a
	// table test uses must fail closed, not signal fd 0.
	manager := &QEMUManager{log: zap.NewNop().Sugar()}
	require.False(t, manager.pidfdCaptured())
	require.Error(t, manager.signalPidfd(unix.SIGKILL))
	_, err := manager.pidfdExited()
	require.Error(t, err)
	manager.releasePidfd()
	require.False(t, manager.pidfdCaptured())
}

// Test_QEMUManager_UnownedLaunchError_LeavesProcessRunning verifies that a
// launch which got no process handle fails closed on a real child: the error
// names the PID for lookup, and the child is neither signalled nor waited for.
func Test_QEMUManager_UnownedLaunchError_LeavesProcessRunning(t *testing.T) {
	manager := &QEMUManager{
		Command: exec.CommandContext(t.Context(), "sleep", "300"),
		log:     zap.NewNop().Sugar(),
	}
	require.NoError(t, manager.Command.Start())
	t.Cleanup(func() {
		_ = manager.Command.Process.Kill()
		_ = manager.Command.Wait()
	})

	err := manager.unownedLaunchError()

	require.ErrorContains(t, err, "qemu launch provided no pidfd; refusing the numeric-PID fallback")
	require.ErrorContains(t, err, fmt.Sprintf("PID %d", manager.Command.Process.Pid))
	require.NoError(t, manager.Command.Process.Signal(unix.Signal(0)), "the child must stay alive")
}

// Test_QEMUManager_Stop_SignalFailureKeepsProcess verifies that a stop whose
// signal did not reach the process reports it and returns: the process, its
// handle and its work directory all stay, instead of a wait for an exit that
// never comes.
func Test_QEMUManager_Stop_SignalFailureKeepsProcess(t *testing.T) {
	// The kernel refuses to signal through a descriptor that is no handle.
	notHandle, err := unix.Open("/dev/null", unix.O_RDWR, 0)
	require.NoError(t, err)

	manager := &QEMUManager{
		WorkDir:   t.TempDir(),
		Command:   exec.CommandContext(t.Context(), "sleep", "300"),
		forceStop: true,
		log:       zap.NewNop().Sugar(),
	}
	stderr, err := manager.Command.StderrPipe()
	require.NoError(t, err)
	logWriter, err := os.Create(filepath.Join(manager.WorkDir, "qemu-output.log"))
	require.NoError(t, err)
	require.NoError(t, manager.Command.Start())
	manager.processExit = make(chan struct{})
	manager.processSupervisor.Go(func() { manager.superviseProcess(manager.Command, stderr, logWriter, manager.processExit) })
	t.Cleanup(func() {
		_ = manager.Command.Process.Kill()
		manager.processSupervisor.Wait()
		_ = unix.Close(notHandle)
	})
	manager.pidfd = &notHandle

	stopped := make(chan error, 1)
	go func() { stopped <- manager.Stop() }()
	select {
	case err := <-stopped:
		require.ErrorContains(t, err, "is left running")
	case <-time.After(30 * time.Second):
		t.Fatal("Stop waited for a process it could not signal")
	}
	require.NoError(t, manager.Command.Process.Signal(unix.Signal(0)), "the process must stay alive")
	require.True(t, manager.pidfdCaptured(), "the handle must stay for a later stop")
	_, err = os.Stat(manager.WorkDir)
	require.NoError(t, err, "the work directory of a running process must stay")
}

// Test_QEMUManager_ExitReasonWaitsForPublication verifies the publication
// boundary of the early-exit reason: the kernel can report the exit while
// the supervisor is still writing the diagnostic, so the reason stays
// generic until the exit channel is closed, and then adopts the published
// classification.
func Test_QEMUManager_ExitReasonWaitsForPublication(t *testing.T) {
	manager := &QEMUManager{log: zap.NewNop().Sugar()}
	exitCh := make(chan struct{})

	// The supervisor is mid-publication: the field is written, the channel
	// is not closed yet. The reason must not observe the field.
	manager.processExitMsg = "in-flight classification"
	require.Equal(t, "pidfd reports the process exited", manager.exitReason(exitCh))

	close(exitCh)
	require.Equal(t, "in-flight classification", manager.exitReason(exitCh))

	manager.processExitMsg = ""
	require.Equal(t, "pidfd reports the process exited", manager.exitReason(exitCh))
}

// Test_PidfdPollVerdict_ClassifiesMasks verifies the poll classification
// contract: only POLLIN and POLLHUP prove an exit, and any POLLERR or
// POLLNVAL is an observation error, never proof of death.
func Test_PidfdPollVerdict_ClassifiesMasks(t *testing.T) {
	cases := []struct {
		name    string
		count   int
		revents int16
		exited  bool
		err     bool
	}{
		{name: "no events", count: 0, revents: 0},
		{name: "readable", count: 1, revents: int16(unix.POLLIN), exited: true},
		{name: "hung up", count: 1, revents: int16(unix.POLLHUP), exited: true},
		{name: "reaped", count: 1, revents: int16(unix.POLLIN | unix.POLLHUP), exited: true},
		{name: "error", count: 1, revents: int16(unix.POLLERR), err: true},
		{name: "error beside readable", count: 1, revents: int16(unix.POLLIN | unix.POLLERR), err: true},
		{name: "error beside hangup", count: 1, revents: int16(unix.POLLHUP | unix.POLLERR), err: true},
		{name: "invalid descriptor", count: 1, revents: int16(unix.POLLNVAL), err: true},
		{name: "invalid beside readable", count: 1, revents: int16(unix.POLLIN | unix.POLLNVAL), err: true},
		{name: "error and invalid", count: 1, revents: int16(unix.POLLERR | unix.POLLNVAL), err: true},
		{name: "readable without poll count", count: 0, revents: int16(unix.POLLIN)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exited, err := pidfdPollVerdict(tc.count, tc.revents)
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.exited, exited)
		})
	}
}

// Test_OverlayDriveArgs_SkipsHostFlushes verifies that the scratch overlay
// is attached with host flushes off, so saving a snapshot never waits on
// the host disk.
func Test_OverlayDriveArgs_SkipsHostFlushes(t *testing.T) {
	require.Equal(
		t,
		[]string{"-drive", "file=/tmp/yvm-main/overlay.qcow2,if=virtio,format=qcow2,cache=unsafe"},
		overlayDriveArgs("/tmp/yvm-main/overlay.qcow2"),
	)
}

// scriptedMonitor is an in-memory monitor connection that echoes each command
// followed by a prompt, as a command with empty output does, and records the
// deadline in force when each command was written.
type scriptedMonitor struct {
	deadline       time.Time
	commands       []string
	writeDeadlines []time.Time
	reply          []byte
}

// Read returns the pending reply, or a timeout once nothing is pending.
func (m *scriptedMonitor) Read(buffer []byte) (int, error) {
	if len(m.reply) == 0 {
		return 0, os.ErrDeadlineExceeded
	}
	count := copy(buffer, m.reply)
	m.reply = m.reply[count:]
	return count, nil
}

// Write records the command and queues its echo and the next prompt.
func (m *scriptedMonitor) Write(data []byte) (int, error) {
	command := strings.TrimSuffix(string(data), "\n")
	m.commands = append(m.commands, command)
	m.writeDeadlines = append(m.writeDeadlines, m.deadline)
	m.reply = []byte(command + "\r\n(qemu) ")
	return len(data), nil
}

// Close accepts closing the in-memory monitor.
func (m *scriptedMonitor) Close() error {
	return nil
}

// LocalAddr returns the in-memory monitor endpoint.
func (m *scriptedMonitor) LocalAddr() net.Addr {
	return testAddress("local")
}

// RemoteAddr returns the in-memory QEMU endpoint.
func (m *scriptedMonitor) RemoteAddr() net.Addr {
	return testAddress("qemu")
}

// SetDeadline records the deadline for the next command.
func (m *scriptedMonitor) SetDeadline(deadline time.Time) error {
	m.deadline = deadline
	return nil
}

// SetReadDeadline accepts read deadlines for the in-memory monitor.
func (m *scriptedMonitor) SetReadDeadline(time.Time) error {
	return nil
}

// SetWriteDeadline accepts write deadlines for the in-memory monitor.
func (m *scriptedMonitor) SetWriteDeadline(time.Time) error {
	return nil
}

// Test_QEMUManager_SendMonitorCommand_SnapshotTimeout verifies that saving or
// loading a snapshot is sent under the long snapshot deadline, while every
// other command keeps the default one.
func Test_QEMUManager_SendMonitorCommand_SnapshotTimeout(t *testing.T) {
	cases := []struct {
		name    string
		command string
		timeout time.Duration
	}{
		{name: "snapshot save", command: "savevm preyanet", timeout: snapshotMonitorTimeout},
		{name: "snapshot load", command: "loadvm baseline", timeout: snapshotMonitorTimeout},
		{name: "resume", command: "cont", timeout: defaultMonitorTimeout},
		{name: "pause", command: "stop", timeout: defaultMonitorTimeout},
		{name: "network query", command: "info usernet", timeout: defaultMonitorTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			monitor := &scriptedMonitor{}
			manager := &QEMUManager{monitorConn: monitor, log: zap.NewNop().Sugar()}

			sent := time.Now()
			response, err := manager.SendMonitorCommand(tc.command)
			answered := time.Now()

			require.NoError(t, err)
			require.Empty(t, response)
			require.Equal(t, []string{tc.command}, monitor.commands)
			deadline := monitor.writeDeadlines[0]
			require.False(t, deadline.Before(sent.Add(tc.timeout)), "deadline %v is shorter than %v", deadline.Sub(sent), tc.timeout)
			require.False(t, deadline.After(answered.Add(tc.timeout)), "deadline %v is longer than %v", deadline.Sub(answered), tc.timeout)
		})
	}
}

// delayedMonitor models storage latency while retaining the monitor protocol.
type delayedMonitor struct {
	net.Conn
	Delay time.Duration
}

func (m delayedMonitor) Write(data []byte) (int, error) {
	time.Sleep(m.Delay)
	return m.Conn.Write(data)
}

// snapshotAgent serves synchronization, freeze and thaw on two connections.
func snapshotAgent(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "qga-snapshot-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	path := filepath.Join(directory, "agent")
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	var tasks errgroup.Group
	t.Cleanup(func() { cancel(); _ = listener.Close(); require.NoError(t, tasks.Wait()) })
	tasks.Go(func() error {
		for _, expected := range []string{"guest-fsfreeze-freeze", "guest-fsfreeze-thaw"} {
			connection, err := listener.Accept()
			if err != nil {
				return err
			}
			err = func() error {
				defer connection.Close()
				stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
				defer stop()
				var delimiter [1]byte
				if _, err := io.ReadFull(connection, delimiter[:]); err != nil {
					return err
				}
				decoder, encoder := json.NewDecoder(connection), json.NewEncoder(connection)
				var request struct {
					Execute   string
					Arguments struct{ ID uint64 }
				}
				if err := decoder.Decode(&request); err != nil {
					return err
				}
				if _, err := connection.Write([]byte{0xff}); err != nil {
					return err
				}
				if err := encoder.Encode(map[string]any{"return": request.Arguments.ID}); err != nil {
					return err
				}
				if err := decoder.Decode(&request); err != nil {
					return err
				}
				if request.Execute != expected {
					return errors.New("unexpected guest request: " + request.Execute)
				}
				return encoder.Encode(map[string]any{"return": 0})
			}()
			if err != nil {
				return err
			}
		}
		return nil
	})
	return path
}

// Test_QEMUManager_SaveSnapshot_SlowStoragePreservesSuccess verifies that a
// save longer than VM readiness retains its success after filesystem cleanup.
func Test_QEMUManager_SaveSnapshot_SlowStoragePreservesSuccess(t *testing.T) {
	path := snapshotAgent(t)
	synctest.Test(t, func(t *testing.T) {
		manager := &QEMUManager{
			guest:       guest.NewClient(path),
			monitorConn: delayedMonitor{Conn: &scriptedMonitor{}, Delay: 3 * time.Minute},
			log:         zap.NewNop().Sugar(),
		}
		require.NoError(t, manager.SaveSnapshot("slow-storage"))
	})
}
