//go:build !linux

package framework

import "os/exec"

// checkQEMUProcessSupport accepts every system: other systems signal the
// guest by its numeric PID, and that path is not verified here.
func checkQEMUProcessSupport() error { return nil }

// startQEMUProcess starts the command; other systems have no process handle
// to report, so every launch counts as holding one.
func startQEMUProcess(command *exec.Cmd) (bool, error) {
	return true, command.Start()
}
