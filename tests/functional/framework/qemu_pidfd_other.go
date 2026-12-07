//go:build !linux

package framework

import "os/exec"

const qemuUsesPidfd = false

func checkQEMUProcessSupport() error              { return nil }
func (q *QEMUManager) armPidfdAtLaunch(*exec.Cmd) {}
func (q *QEMUManager) startProcess(command *exec.Cmd) error {
	return command.Start()
}
func (q *QEMUManager) pidfdExited() (bool, error) { return false, nil }
func (q *QEMUManager) releasePidfd()              {}
func (q *QEMUManager) killQEMUProcess() error     { return q.Command.Process.Kill() }
