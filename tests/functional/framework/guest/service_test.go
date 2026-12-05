package guest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework/guest"
)

// serviceRunner supplies one systemd result while recording the invocation.
type serviceRunner struct {
	Result    guest.Result
	Error     error
	Arguments []string
}

func (m *serviceRunner) Run(_ context.Context, path string, arguments ...string) (guest.Result, error) {
	m.Arguments = append([]string{path}, arguments...)
	return m.Result, m.Error
}

// Test_ServiceManager_WaitBoot_CompletedStates verifies that degraded boot is
// accepted but incomplete boot and transport failures cannot satisfy readiness.
func Test_ServiceManager_WaitBoot_CompletedStates(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   string
		failure error
		ready   bool
	}{
		{name: "running", state: "running\n", ready: true},
		{name: "degraded", state: "degraded\n", failure: &guest.ExitError{Result: guest.Result{ExitCode: 1}}, ready: true},
		{name: "still starting", state: "starting\n", failure: &guest.ExitError{Result: guest.Result{ExitCode: 1}}},
		{name: "lost reply", state: "degraded\n", failure: errors.New("connection lost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &serviceRunner{Result: guest.Result{Stdout: []byte(tc.state)}, Error: tc.failure}
			err := guest.NewServiceManager(runner).WaitBoot(t.Context())
			if tc.ready {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Equal(t, []string{"/usr/bin/systemctl", "is-system-running", "--wait"}, runner.Arguments)
		})
	}
}
