package framework

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

const qemuUsesPidfd = true

func checkQEMUProcessSupport() error {
	fd, err := unix.PidfdOpen(unix.Getpid(), 0)
	if err != nil {
		return fmt.Errorf("QEMU requires pidfd support: %w", err)
	}
	defer unix.Close(fd)
	if err := unix.PidfdSendSignal(fd, 0, nil, 0); err != nil {
		return fmt.Errorf("QEMU requires pidfd signalling: %w", err)
	}
	return nil
}

// armPidfdAtLaunch binds process identity at fork rather than reopening a PID.
// The caller holds the lifecycle lock: the launch then writes the handle.
func (q *QEMUManager) armPidfdAtLaunch(command *exec.Cmd) {
	fd := -1
	q.pidfd = &fd
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.PidFD = q.pidfd
}

// startProcess arms the launch handle and starts the command under the
// lifecycle lock, so no stop or observation reads the handle while the launch
// writes it.
func (q *QEMUManager) startProcess(command *exec.Cmd) error {
	q.pidfdMu.Lock()
	defer q.pidfdMu.Unlock()
	q.armPidfdAtLaunch(command)
	return command.Start()
}

func (q *QEMUManager) killQEMUProcess() error { return q.signalPidfd(unix.SIGKILL) }

// signalPidfd holds the lifecycle lock until the signal is sent, so a
// concurrent release cannot close the handle under the signal.
func (q *QEMUManager) signalPidfd(sig unix.Signal) error {
	q.pidfdMu.Lock()
	defer q.pidfdMu.Unlock()
	if !q.holdsPidfd() {
		return errors.New("no launch pidfd to signal")
	}
	return unix.PidfdSendSignal(*q.pidfd, sig, nil, 0)
}

// pidfdPollVerdict separates a failed observation from a confirmed exit.
func pidfdPollVerdict(count int, revents int16) (bool, error) {
	if revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
		return false, errors.New("polling the launch pidfd failed")
	}
	return count == 1 && revents&(unix.POLLIN|unix.POLLHUP) != 0, nil
}

func (q *QEMUManager) pidfdExited() (bool, error) {
	q.pidfdMu.Lock()
	defer q.pidfdMu.Unlock()
	if !q.holdsPidfd() {
		return false, errors.New("no launch pidfd to poll")
	}
	fds := []unix.PollFd{{Fd: int32(*q.pidfd), Events: unix.POLLIN}}
	for {
		count, err := unix.Poll(fds, 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return false, err
		}
		return pidfdPollVerdict(count, fds[0].Revents)
	}
}

// releasePidfd runs after the terminal wait so a pending stop can still signal.
// The lifecycle lock hands the handle to one closer; a concurrent release
// finds none and leaves the descriptor alone.
func (q *QEMUManager) releasePidfd() {
	q.pidfdMu.Lock()
	defer q.pidfdMu.Unlock()
	if q.holdsPidfd() {
		_ = unix.Close(*q.pidfd)
		*q.pidfd = -1
	}
}
