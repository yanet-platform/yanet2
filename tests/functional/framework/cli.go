package framework

import (
	"context"
	"fmt"
	"time"

	"github.com/yanet-platform/yanet2/tests/functional/framework/guest"
	"go.uber.org/zap"
)

// commandRunner is the command transport shared by test-scoped wrappers.
type commandRunner interface {
	Run(context.Context, string, ...string) (guest.Result, error)
}

// CLIManager executes independent shell commands through the guest agent.
// Output and status come from the protocol, never from the interactive console.
type CLIManager struct {
	qemu   *QEMUManager
	runner commandRunner
	log    *zap.SugaredLogger
}

type CLIOption func(*CLIManager) error

func CLIWithLog(log *zap.SugaredLogger) CLIOption {
	return func(manager *CLIManager) error { manager.log = log; return nil }
}

func NewCLIManager(qemu *QEMUManager, options ...CLIOption) (*CLIManager, error) {
	manager := &CLIManager{qemu: qemu, runner: qemu.Guest(), log: zap.NewNop().Sugar()}
	for _, option := range options {
		if err := option(manager); err != nil {
			return nil, err
		}
	}
	return manager, nil
}

// ExecuteCommand runs one shell command with the default command deadline.
func (m *CLIManager) ExecuteCommand(command string) (string, error) {
	return m.ExecuteCommandWithTimeout(command, 30*time.Second)
}

// ExecuteCommandWithTimeout bounds both guest execution and host waiting.
func (m *CLIManager) ExecuteCommandWithTimeout(command string, timeout time.Duration) (string, error) {
	if m.qemu != nil && (m.qemu.Command == nil || m.qemu.Command.Process == nil) {
		return "", fmt.Errorf("QEMU VM is not running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// Preserve the root shell working directory and ordered stdout/stderr.
	result, err := m.runner.Run(ctx, "/bin/bash", "-c", "exec 2>&1\ncd /root || exit\n"+command)
	output := string(result.Stdout) + string(result.Stderr)
	m.log.Desugar().Debug("guest command finished", zap.String("command", command), zap.Error(err))
	if err != nil {
		return output, fmt.Errorf("guest command %q: %w", command, err)
	}
	return output, nil
}

// ExecuteCommands stops at the first failed command, preserving earlier output.
func (m *CLIManager) ExecuteCommands(commands ...string) ([]string, error) {
	outputs := make([]string, 0, len(commands))
	for _, command := range commands {
		output, err := m.ExecuteCommand(command)
		outputs = append(outputs, output)
		if err != nil {
			return outputs, err
		}
	}
	return outputs, nil
}

// ExecuteCommandsSeparately returns the outcome of every command.
func (m *CLIManager) ExecuteCommandsSeparately(commands ...string) ([]string, []error) {
	outputs := make([]string, len(commands))
	failures := make([]error, len(commands))
	for idx, command := range commands {
		outputs[idx], failures[idx] = m.ExecuteCommand(command)
	}
	return outputs, failures
}

// WithLog shares the transport with another test-scoped wrapper.
func (m *CLIManager) WithLog(log *zap.SugaredLogger) *CLIManager {
	return &CLIManager{qemu: m.qemu, runner: m.runner, log: log}
}
