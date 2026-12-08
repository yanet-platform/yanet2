package framework

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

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

// Test_QEMUManager_Stop_ReapsChildAndReleasesHandle verifies terminal wait
// and handle release after stopping a real child.
func Test_QEMUManager_Stop_ReapsChildAndReleasesHandle(t *testing.T) {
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

// Test_QEMUManager_PidfdConcurrentStop verifies that concurrent stops share
// one handle safely: the signal reaches the child, every later stop finds the
// handle released, and the release is one. The race detector is what checks
// the ownership of the handle.
func Test_QEMUManager_PidfdConcurrentStop(t *testing.T) {
	manager := &QEMUManager{
		Command: exec.CommandContext(t.Context(), "sleep", "300"),
		log:     zap.NewNop().Sugar(),
	}
	require.NoError(t, manager.startProcess(manager.Command))
	t.Cleanup(func() {
		_ = manager.Command.Process.Kill()
		_, _ = manager.Command.Process.Wait()
	})

	// The signal goes out before the stops race, so the death of the child
	// does not depend on which stop wins.
	require.NoError(t, manager.signalPidfd(unix.SIGKILL))

	var stops sync.WaitGroup
	for range 8 {
		stops.Go(func() {
			_ = manager.signalPidfd(unix.SIGKILL)
			_, _ = manager.pidfdExited()
			manager.releasePidfd()
			_ = manager.pidfdCaptured()
		})
	}
	stops.Wait()

	require.Contains(t, classifyProcessExit(manager.Command, manager.Command.Wait()), "killed by signal 9")
	require.False(t, manager.pidfdCaptured(), "the handle must release exactly once")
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

// Test_QEMUManager_Stop_OtherStopFinishesFirst verifies that a stop which saw
// the process alive still succeeds when another stop finishes the process.
//
// The other stop kills the process and releases the handle before the first
// one signals: the closed exit channel then tells the outcome, so no stop
// reports a finished process as left running.
func Test_QEMUManager_Stop_OtherStopFinishesFirst(t *testing.T) {
	manager := &QEMUManager{
		WorkDir: t.TempDir(),
		Command: exec.CommandContext(t.Context(), "sleep", "300"),
		log:     zap.NewNop().Sugar(),
	}
	stderr, err := manager.Command.StderrPipe()
	require.NoError(t, err)
	logWriter, err := os.Create(filepath.Join(manager.WorkDir, "qemu-output.log"))
	require.NoError(t, err)
	manager.processExit = make(chan struct{})
	require.NoError(t, manager.startProcess(manager.Command))
	manager.processSupervisor.Go(func() { manager.superviseProcess(manager.Command, stderr, logWriter, manager.processExit) })
	t.Cleanup(func() {
		_ = manager.Command.Process.Kill()
		manager.processSupervisor.Wait()
		manager.releasePidfd()
	})

	// The first stop closes the monitor connection before it checks the exit,
	// and the held lifecycle lock then keeps it at its signal. The pipe thus
	// places it between the two, where the other end of the race belongs.
	monitor, monitorPeer := net.Pipe()
	defer monitorPeer.Close()
	manager.monitorConn = monitor
	manager.pidfdMu.Lock()
	first := make(chan error, 1)
	go func() { first <- manager.Stop() }()
	_, err = monitorPeer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)

	// The work of the other stop: the process dies, the supervisor publishes
	// the exit, and the handle is released as that stop does after its wait.
	require.NoError(t, manager.Command.Process.Kill())
	<-manager.processExit
	require.NoError(t, unix.Close(*manager.pidfd))
	*manager.pidfd = -1
	manager.pidfdMu.Unlock()

	select {
	case err := <-first:
		require.NoError(t, err, "a stop that raced a finished stop must succeed")
	case <-time.After(30 * time.Second):
		t.Fatal("Stop did not return")
	}
	require.False(t, manager.pidfdCaptured(), "the handle must stay released")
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
