package operator_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/operators/pipeline/internal/operator"
)

// Test_ShippedDefaultConfig_NoUnknownKeys guards the shipped default config
// against a key that matches no field in operator.Config.
func Test_ShippedDefaultConfig_NoUnknownKeys(t *testing.T) {
	data, err := os.ReadFile("../../etc/yanet2/yanet-pipeline-operator-default.yaml")
	require.NoError(t, err)
	require.NoError(t, xcfg.CheckKnownKeys[operator.Config](data))
}

// Test_ShippedDefaultConfig_OmittedServerEndpointUsesEphemeralPort verifies
// that the shipped file inherits the loopback port-zero listener endpoint.
func Test_ShippedDefaultConfig_OmittedServerEndpointUsesEphemeralPort(t *testing.T) {
	config, err := xcfg.LoadConfig[operator.Config](
		"../../etc/yanet2/yanet-pipeline-operator-default.yaml",
	)
	require.NoError(t, err)
	require.Equal(t, "[::1]:0", config.Server.Endpoint.Unwrap())
}

// Test_Config_RejectsDuplicateGateways verifies that two gateways sharing a
// name are refused at decode time.
func Test_Config_RejectsDuplicateGateways(t *testing.T) {
	raw := `
gateways:
  - name: numa0
    endpoint: "[::1]:8080"
  - name: numa0
    endpoint: "[::1]:8082"
`
	cfg := operator.DefaultConfig()
	err := xcfg.Decode([]byte(raw), cfg)
	require.ErrorContains(t, err, `duplicate gateway name "numa0"`)
}

// Test_Config_DecodesUnifiedDeviceList verifies that plain and vlan devices
// decode from one kind-annotated list with the vlan subtype field in place.
func Test_Config_DecodesUnifiedDeviceList(t *testing.T) {
	raw := `
gateways: [{name: numa0, endpoint: "[::1]:8080"}]
pipelines:
  - {name: main, functions: ["fn:route"]}
devices:
  - {kind: plain, name: eth0, input: [{name: main, weight: 1}]}
  - {kind: vlan, name: eth0.100, vlan: 100, output: [{name: main, weight: 2}]}
`
	cfg := operator.DefaultConfig()
	require.NoError(t, xcfg.Decode([]byte(raw), cfg))
	require.Equal(t, operator.DeviceKindPlain, cfg.Devices[0].Kind)
	require.Equal(t, operator.DeviceKindVlan, cfg.Devices[1].Kind)
	require.Equal(t, uint32(100), cfg.Devices[1].VLAN)
	require.Equal(t, "main", cfg.Devices[1].Output[0].Name)
}

// Test_Config_RejectsInvalidDevices verifies that a device entry breaking
// one validation rule is refused with the rule it broke.
func Test_Config_RejectsInvalidDevices(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		err  string
	}{
		{
			name: "unknown kind",
			raw:  "devices: [{kind: vxlan, name: eth0}]",
			err:  `unknown kind "vxlan"`,
		},
		{
			name: "vlan id out of range",
			raw:  "devices: [{kind: vlan, name: eth0.4096, vlan: 4096}]",
			err:  "vlan 4096 must be in range 0..4094",
		},
		{
			name: "dangling input ref",
			raw: `
devices:
  - {kind: plain, name: eth0, input: [{name: main, weight: 1}]}
`,
			err: `references undeclared pipeline "main"`,
		},
		{
			name: "dangling output ref",
			raw: `
pipelines: [{name: main, functions: []}]
devices:
  - {kind: plain, name: eth0, output: [{name: bypass, weight: 1}]}
`,
			err: `references undeclared pipeline "bypass"`,
		},
		{
			name: "duplicate device name",
			raw: `
pipelines: [{name: main, functions: []}]
devices:
  - {kind: plain, name: eth0, input: [{name: main, weight: 1}]}
  - {kind: vlan, name: eth0, vlan: 100, input: [{name: main, weight: 1}]}
`,
			err: `duplicate device name "eth0" at index 1`,
		},
		{
			name: "duplicate pipeline name",
			raw:  "pipelines: [{name: main, functions: []}, {name: main, functions: []}]",
			err:  `duplicate pipeline name "main" at index 1`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := "gateways: [{name: numa0, endpoint: \"[::1]:8080\"}]\n" + tc.raw
			cfg := operator.DefaultConfig()
			err := xcfg.Decode([]byte(raw), cfg)
			require.ErrorContains(t, err, tc.err)
		})
	}
}
