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
func (q *QEMUManager) armPidfdAtLaunch(command *exec.Cmd) {
	fd := -1
	q.pidfd = &fd
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.PidFD = q.pidfd
}

func (q *QEMUManager) killQEMUProcess() error { return q.signalPidfd(unix.SIGKILL) }

func (q *QEMUManager) signalPidfd(sig unix.Signal) error {
	if !q.pidfdCaptured() {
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
	if !q.pidfdCaptured() {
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
func (q *QEMUManager) releasePidfd() {
	if q.pidfdCaptured() {
		_ = unix.Close(*q.pidfd)
		*q.pidfd = -1
	}
}
