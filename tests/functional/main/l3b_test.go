package functional

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// l3bControlplaneConfig is the baseline control plane configuration with the
// L3B agent attached.
//
// The shared baseline leaves the agent out to keep its memory budget: with
// the L3B arena beside the default agents, the pool could no longer hold two
// agent sets, which a control-plane restart beside a running dataplane
// needs. The scenario restarts YANET with this configuration instead.
func l3bControlplaneConfig(t *testing.T, permitMS, tcpMS int) string {
	t.Helper()

	agent := fmt.Sprintf(`  l3b:
    instance_id: 0
    memory_requirements: 8MB
    policy:
      create_permit_lifetime_ms: %d
      list_max_records: 1234
      read_max_response_bytes: 4096
      session_timeouts: {tcp: %d, tcp_syn: 0, tcp_time_wait: 765}
`, permitMS, tcpMS)
	baseline := framework.DefaultControlplaneConfig()
	require.Equal(t, 1, strings.Count(baseline, "\nmodules:\n"), "the baseline template holds one modules section")
	require.NotContains(t, baseline, "  l3b:\n", "the baseline template attaches L3B itself: drop the attachment here")
	return strings.Replace(baseline, "\nmodules:\n", "\nmodules:\n"+agent, 1)
}
