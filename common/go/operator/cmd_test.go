package operator_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/common/go/operator"
)

type shutdownOperator struct{ failure bool }

func (m shutdownOperator) Close() error { return nil }

func (m shutdownOperator) Run(ctx context.Context) error {
	// Cover the interval before the concurrent signal handler subscribes.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	defer signal.Stop(signals)
	for ctx.Err() == nil {
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
	if m.failure {
		return errors.New("withdrawal failed")
	}
	return nil
}

// Test_Run_WithdrawalAfterSignal verifies that only successful shutdown exits cleanly.
func Test_Run_WithdrawalAfterSignal(t *testing.T) {
	if mode := os.Getenv("YANET_TEST_WITHDRAW"); mode != "" {
		os.Args = []string{"operator", "--config", os.Getenv("YANET_TEST_CONFIG")}
		err := operator.Run("operator", "", func(*struct{}, *zap.Logger) (operator.Runnable, error) {
			return shutdownOperator{failure: mode == "failure"}, nil
		})
		if err != nil {
			os.Exit(1)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0600))
	for _, tc := range []struct {
		name string
		exit int
	}{{"success", 0}, {"failure", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^Test_Run_WithdrawalAfterSignal$")
			command.Env = append(os.Environ(), "YANET_TEST_WITHDRAW="+tc.name, "YANET_TEST_CONFIG="+path)
			output, err := command.CombinedOutput()
			require.NotNil(t, command.ProcessState, "%v", err)
			require.Equal(t, tc.exit, command.ProcessState.ExitCode(), "%s", output)
		})
	}
}
