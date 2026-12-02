package framework

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework/guest"
	"go.uber.org/zap"
)

// recordingRunner records shell commands and returns a chosen transport result.
type recordingRunner struct {
	commands []string
	result   guest.Result
	failure  error
}

func (m *recordingRunner) Run(ctx context.Context, path string, arguments ...string) (guest.Result, error) {
	if _, ok := ctx.Deadline(); !ok {
		panic("missing command deadline")
	}
	if path != "/bin/bash" || len(arguments) != 2 || arguments[0] != "-c" {
		panic("unexpected command")
	}
	m.commands = append(m.commands, strings.TrimPrefix(arguments[1], "exec 2>&1\ncd /root || exit\n"))
	return m.result, m.failure
}

// Test_CLIManager_ExecuteCommand_PreservesOutputAndFailure verifies that command
// status and bytes survive without interpreting prompt-like or marker-like text.
func Test_CLIManager_ExecuteCommand_PreservesOutputAndFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{name: "success"}, {name: "exit", failure: &guest.ExitError{Result: guest.Result{ExitCode: 7}}},
		{name: "transport", failure: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := "root@guest# CMD_END_123\n\x00\x1b[31merror\n"
			runner := &recordingRunner{result: guest.Result{Stdout: []byte(output)}, failure: tc.failure}
			manager := &CLIManager{runner: runner, log: zap.NewNop().Sugar()}
			actual, err := manager.ExecuteCommand("printf '%s' '$literal'")
			require.Equal(t, output, actual)
			if tc.failure == nil {
				require.NoError(t, err)
			} else {
				require.True(t, errors.Is(err, tc.failure))
			}
			require.Equal(t, []string{"printf '%s' '$literal'"}, runner.commands)
		})
	}
}
