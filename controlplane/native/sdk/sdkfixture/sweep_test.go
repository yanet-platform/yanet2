//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
)

// Test_NewSweepConfig_RefusesInvalidInput verifies that a name its field
// cannot hold, a state's included, and a state named twice are refused
// before the agent is touched.
//
// The owner is attached to nothing, so a build that reaches for its memory
// panics, which fails the case.
func Test_NewSweepConfig_RefusesInvalidInput(t *testing.T) {
	cases := []struct {
		name   string
		config string
		states []string
		want   error
	}{
		{
			name:   "name without room for its terminator",
			config: strings.Repeat("n", len(layout.CpModule{}.Name)),
			want:   cpconfig.ErrInvalidName,
		},
		{
			name:   "state name without room for its terminator",
			config: "sweep",
			states: []string{"first", strings.Repeat("s", len(layout.CpObject{}.Name))},
			want:   cpconfig.ErrInvalidName,
		},
		{
			name:   "state named twice",
			config: "sweep",
			states: []string{"first", "second", "first"},
			want:   sdkfixture.ErrInvalidArgument,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() {
				_, err = sdkfixture.NewSweepConfig(&agent.Agent{}, tc.config, tc.states)
			})

			require.ErrorIs(t, err, tc.want)
		})
	}
}
