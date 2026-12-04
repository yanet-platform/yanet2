package decap_test

import (
	"net/netip"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
)

// Test_Restart_WithoutRelease_ReclaimsSupersededAgents verifies that
// republishing without releasing never leaks an agent arena per restart.
//
// Each round republishes the same module name and abandons the owner's
// handle, modeling a control plane that crashed before cleanup. Once the
// published generation no longer references the previous attachment, its
// arena must be reclaimed despite the abandoned handle.
func Test_Restart_WithoutRelease_ReclaimsSupersededAgents(t *testing.T) {
	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(datasize.MB * 16),
		DPMemory:    uint64(datasize.MB * 4),
		Workers:     1,
		Devices:     []string{"port0"},
		Modules:     []string{"decap"},
		DeviceTypes: []string{"plain"},
	})
	instance := harness.Instance()
	const agentName = "decap-restart"
	const moduleName = "decap0"

	var baselineFreeBytes uint64
	for round := range 6 {
		owner, err := agent.Attach(instance, agentName, uint64(datasize.MB))
		require.NoErrorf(t, err, "round %d: attach failed", round)

		// Abandoning the owner's handle models a crash before cleanup.
		_, err = newBackend(t, harness, owner).Update(
			moduleName,
			decap.PrefixSets{Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}},
		)
		require.NoErrorf(t, err, "round %d: publish failed", round)

		instances := agentInstances(t, instance, agentName)
		require.Lenf(
			t, instances, 1,
			"round %d: %d superseded generation(s) were not reclaimed",
			round, len(instances)-1,
		)

		if round == 0 {
			baselineFreeBytes = instances[0].FreeBytes
		} else {
			require.Equalf(
				t, baselineFreeBytes, instances[0].FreeBytes,
				"round %d: free bytes drifted from the round-0 baseline",
				round,
			)
		}
	}
}

// agentInstances returns the named agent's current attachment and any
// superseded attachments whose arenas have not yet been reclaimed.
func agentInstances(
	t *testing.T, instance *zone.Instance, name string,
) []zone.AgentInstance {
	t.Helper()

	for _, agentInfo := range instance.Agents() {
		if agentInfo.Name == name {
			return agentInfo.Instances
		}
	}

	t.Fatalf("agent %q not found in dataplane config", name)
	return nil
}
