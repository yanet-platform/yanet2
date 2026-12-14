package framework

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// checkQEMUProcessSupport verifies that this kernel provides process handles.
//
// The standard library keeps one for every process it starts and sends that
// process's signals through it. Without them the library falls back to the
// numeric pid, so the launch is refused here instead.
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
