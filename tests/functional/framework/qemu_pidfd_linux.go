package framework

import (
	"fmt"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// checkQEMUProcessSupport verifies that this kernel provides process handles.
//
// A machine without them cannot launch a guest at all: a launch would fall
// back to the numeric PID, which may later belong to another process.
func checkQEMUProcessSupport() error {
	handle, err := unix.PidfdOpen(unix.Getpid(), 0)
	if err != nil {
		return fmt.Errorf("QEMU requires pidfd support: %w", err)
	}
	defer unix.Close(handle)
	if err := unix.PidfdSendSignal(handle, 0, nil, 0); err != nil {
		return fmt.Errorf("QEMU requires pidfd signalling: %w", err)
	}
	return nil
}

// startQEMUProcess starts the command and reports whether the kernel handed
// over its process handle.
//
// The standard library signals the started process through the handle it
// keeps itself, so the descriptor requested here is closed again once it has
// proved that the handle exists.
func startQEMUProcess(command *exec.Cmd) (bool, error) {
	pidfd := -1
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.PidFD = &pidfd
	err := command.Start()
	if pidfd >= 0 {
		_ = unix.Close(pidfd)
	}
	return pidfd >= 0, err
}
