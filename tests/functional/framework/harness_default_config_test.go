package framework_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/yncp"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// TestDefaultControlplaneConfig_NoUnknownKeys guards the functional harness's
// baseline controlplane YAML against a key that matches no field in
// yncp.Config, the same check the director now applies at startup.
func TestDefaultControlplaneConfig_NoUnknownKeys(t *testing.T) {
	require.NoError(t, xcfg.CheckKnownKeys[yncp.Config]([]byte(framework.DefaultControlplaneConfig())))
}

// TestDefaultControlplaneConfig_StartsIntendedSet decodes the harness's
// baseline controlplane YAML through the same path the director's main()
// drives, and asserts every module and device the YAML lists actually
// starts, since an absent modules/devices key now means the module or
// device is not started at all.
func TestDefaultControlplaneConfig_StartsIntendedSet(t *testing.T) {
	cfg := &yncp.Config{}
	cfg.Default()

	err := xcfg.Decode([]byte(framework.DefaultControlplaneConfig()), cfg, xcfg.WithKnownFields())
	require.NoError(t, err)

	require.NotNil(t, cfg.Modules.Route.Unwrap())
	require.NotNil(t, cfg.Modules.RouteMPLS.Unwrap())
	require.NotNil(t, cfg.Modules.Decap.Unwrap())
	require.NotNil(t, cfg.Modules.DSCP.Unwrap())
	require.NotNil(t, cfg.Modules.Forward.Unwrap())
	require.NotNil(t, cfg.Modules.NAT64.Unwrap())
	require.NotNil(t, cfg.Modules.Pdump.Unwrap())
	require.NotNil(t, cfg.Modules.ACL.Unwrap())
	require.NotNil(t, cfg.Modules.Mirror.Unwrap())
	require.NotNil(t, cfg.Modules.Blackhole.Unwrap())
	require.NotNil(t, cfg.Modules.Unrdup.Unwrap())
	require.NotNil(t, cfg.Modules.L3B.Unwrap())

	require.NotNil(t, cfg.Devices.Plain.Unwrap())
	require.NotNil(t, cfg.Devices.Vlan.Unwrap())
	// Trafgen is deliberately absent from the harness config, matching the
	// shipped default: the harness never relied on it.
	require.Nil(t, cfg.Devices.Trafgen.Unwrap())
}

// Test_DataplaneConfig_MemoryBudgets verifies that agents fit the guest pool
// with and without runtime plugins.
func Test_DataplaneConfig_MemoryBudgets(t *testing.T) {
	for _, tc := range []struct {
		Name               string
		PluginDir          string
		ControlplaneMemory string
	}{
		{Name: "default agents", ControlplaneMemory: "240 MiB"},
		{Name: "plugin agents", PluginDir: "/tmp/plugins", ControlplaneMemory: "256 MiB"},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			config := framework.DataplaneConfig(framework.DataplaneOptions{
				PluginDir: tc.PluginDir,
			})
			require.Contains(t, config, "  dpdk_memory: 64\n")
			require.Contains(t, config, "    - dp_memory: 64 MiB\n")
			require.Contains(t, config, "      cp_memory: "+tc.ControlplaneMemory+"\n")
		})
	}
}

// Test_DefaultControlplaneConfig_L3BAgent verifies that legacy l3b receives
// its explicit memory allocation and its CLI is included in guest staging.
func Test_DefaultControlplaneConfig_L3BAgent(t *testing.T) {
	require.Contains(t, framework.DefaultControlplaneConfig(),
		"  l3b:\n    instance_id: 0\n    memory_requirements: 64MB\n",
	)
	require.Contains(t, framework.CLIBinaryNames, "yanet-cli-l3b")
}
