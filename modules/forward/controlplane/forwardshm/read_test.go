//go:build linux && (amd64 || arm64)

package forwardshm_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// Test_RuleCounterNames_NamesSharedCounterOnce verifies that the names come
// in rule order without the generic counters, each once however many rules
// count under it.
func Test_RuleCounterNames_NamesSharedCounterOnce(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules())

	names := forwardshm.RuleCounterNames(&config.CpModule)

	require.Equal(t, []string{"vlan", "web", "web6", "tunnels", "one side"}, names)
}
