package operator_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	decapfb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decapfb/v1"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	pdumpfb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpfb/v1"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	"github.com/yanet-platform/yanet2/operators/generic/operator"
)

// shippedInstanceConfigs lists the instance configs the package installs
// under /etc/yanet2/generic-operator.d, relative to this test.
var shippedInstanceConfigs = []string{
	"../etc/yanet2/generic-operator.d/forward-default.yaml",
	"../etc/yanet2/generic-operator.d/decap-default.yaml",
	"../etc/yanet2/generic-operator.d/pdump-default.yaml",
}

// Test_Config_PollInterval verifies that polling is opt-in and that an invalid
// interval is refused before the operator starts.
func Test_Config_PollInterval(t *testing.T) {
	cases := []struct {
		name    string
		setting string
		want    time.Duration
		wantErr string
	}{
		{name: "omitted interval disables polling"},
		{name: "explicit zero disables polling", setting: "poll_interval: 0s\n"},
		{name: "positive interval enables polling", setting: "poll_interval: 2s\n", want: 2 * time.Second},
		{name: "negative interval is rejected", setting: "poll_interval: -1s\n", wantErr: "poll_interval must not be negative"},
		{name: "malformed interval is rejected", setting: "poll_interval: soon\n", wantErr: "cannot unmarshal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := operator.DefaultConfig()
			err := xcfg.Decode([]byte(tc.setting+routeMPLSInstance("unused.yaml")), cfg, xcfg.WithKnownFields())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.PollInterval)
		})
	}
}

// Test_ShippedInstanceConfigs_NoUnknownKeys guards the shipped instance
// configs against unknown keys, including inside a function entry.
func Test_ShippedInstanceConfigs_NoUnknownKeys(t *testing.T) {
	for _, path := range shippedInstanceConfigs {
		t.Run(path, func(t *testing.T) {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, xcfg.CheckKnownKeys[operator.Config](data))
		})
	}
}

// Test_ShippedInstanceConfigs_ConstructEndToEnd verifies that every
// shipped instance config decodes and constructs an operator.
//
// Construction loads each payload file and decodes it against the
// spelled method, so the shipped payloads are covered too.
func Test_ShippedInstanceConfigs_ConstructEndToEnd(t *testing.T) {
	for _, path := range shippedInstanceConfigs {
		t.Run(path, func(t *testing.T) {
			cfg, err := xcfg.LoadConfig[operator.Config](path)
			require.NoError(t, err)
			require.NotEmpty(t, cfg.Configs)
			require.NotEmpty(t, cfg.Functions)

			// The shipped files reference install paths, which the
			// repository keeps under etc/yanet2.
			for idx := range cfg.Configs {
				cfg.Configs[idx].File = xcfg.MustNonEmptyString(strings.Replace(
					cfg.Configs[idx].File.Unwrap(), "/etc/yanet2/", "../etc/yanet2/", 1,
				))
			}

			runnable, err := operator.NewOperator(cfg,
				operator.WithFlatBuffers(
					decapfb.DecapService_BinarySchema,
					forwardfb.ForwardService_BinarySchema,
					pdumpfb.PdumpService_BinarySchema,
					ringfb.RingService_BinarySchema,
				),
			)
			require.NoError(t, err)
			require.NoError(t, runnable.Close())
		})
	}
}

// Test_FunctionConfig_IgnorePdump_DefaultsTrue verifies that an omitted
// ignore_pdump key defaults to true.
func Test_FunctionConfig_IgnorePdump_DefaultsTrue(t *testing.T) {
	raw := `
name: fn:decap
chains:
  - chain:
      name: default
      modules:
        - type: decap
          name: decap0
    weight: 1
`
	var function operator.FunctionConfig
	require.NoError(t, yaml.Unmarshal([]byte(raw), &function))
	require.True(t, function.IgnorePdump)
}

// Test_FunctionConfig_IgnorePdump_ExplicitFalse verifies that an explicit
// ignore_pdump false is preserved.
func Test_FunctionConfig_IgnorePdump_ExplicitFalse(t *testing.T) {
	raw := `
name: fn:decap
ignore_pdump: false
chains:
  - chain:
      name: default
      modules:
        - type: decap
          name: decap0
    weight: 1
`
	var function operator.FunctionConfig
	require.NoError(t, yaml.Unmarshal([]byte(raw), &function))
	require.False(t, function.IgnorePdump)
}

// Test_FunctionConfig_AsFunction verifies that a spelled function
// retains its chain weight, order and module identity.
func Test_FunctionConfig_AsFunction(t *testing.T) {
	raw := `
name: fn:decap
chains:
  - chain:
      name: default
      modules:
        - type: decap
          name: decap0
    weight: 2
`
	var function operator.FunctionConfig
	require.NoError(t, xcfg.Decode([]byte(raw), &function))

	decoded := function.AsFunction()
	require.Equal(t, "fn:decap", decoded.Id.Name)
	require.Len(t, decoded.Chains, 1)
	require.Equal(t, uint64(2), decoded.Chains[0].Weight)
	chain := decoded.Chains[0].Chain
	require.Equal(t, "default", chain.Name)
	require.Len(t, chain.Modules, 1)
	require.Equal(t, "decap", chain.Modules[0].Type)
	require.Equal(t, "decap0", chain.Modules[0].Name)
}

// Test_FunctionConfig_RejectsOmittedChainWeight verifies that a chains
// entry without an explicit weight is refused.
func Test_FunctionConfig_RejectsOmittedChainWeight(t *testing.T) {
	raw := `
name: fn:decap
chains:
  - chain:
      name: default
      modules:
        - type: decap
          name: decap0
`
	var function operator.FunctionConfig
	err := xcfg.Decode([]byte(raw), &function)
	require.ErrorContains(t, err, "value must be set explicitly")
	require.ErrorContains(t, err, "weight")
}

// Test_FunctionConfig_AcceptsExplicitZeroWeight verifies that a spelled
// weight of zero still decodes, since zero deliberately disables a chain.
func Test_FunctionConfig_AcceptsExplicitZeroWeight(t *testing.T) {
	raw := `
name: fn:decap
chains:
  - chain:
      name: default
      modules:
        - type: decap
          name: decap0
    weight: 0
`
	var function operator.FunctionConfig
	require.NoError(t, xcfg.Decode([]byte(raw), &function))
	require.Equal(t, uint64(0), function.AsFunction().Chains[0].Weight)
}

// Test_Config_UnknownFunctionKeyIsCaught verifies that the known-keys walk
// sees inside a function entry, so a misspelled key there is reported.
func Test_Config_UnknownFunctionKeyIsCaught(t *testing.T) {
	raw := `
name: decap
configs:
  - name: decap0
    method: modules.decap.controlplane.decapfb.v1.DecapService/UpdateConfig
    file: /etc/yanet2/decap.d/default.yaml
functions:
  - name: fn:decap
    chain: []
`
	err := xcfg.CheckKnownKeys[operator.Config]([]byte(raw))
	require.ErrorContains(t, err, "chain")
}

// Test_Config_RejectsDuplicateGateways verifies that two gateways sharing
// a name are refused at decode time.
func Test_Config_RejectsDuplicateGateways(t *testing.T) {
	raw := `
name: forward
gateways:
  - name: numa0
    endpoint: "[::1]:8080"
  - name: numa0
    endpoint: "[::1]:8082"
configs:
  - name: decap0
    method: modules.decap.controlplane.decapfb.v1.DecapService/UpdateConfig
    file: /etc/yanet2/decap.d/default.yaml
`
	cfg := operator.DefaultConfig()
	err := xcfg.Decode([]byte(raw), cfg)
	require.ErrorContains(t, err, `duplicate gateway name "numa0"`)
}

// Test_Config_RejectsDuplicateConfigEntry verifies that pushing the same
// config through the same method twice is refused.
//
// The two entries spell the method with and without the leading slash,
// which the transport treats as one RPC.
func Test_Config_RejectsDuplicateConfigEntry(t *testing.T) {
	raw := `
name: decap
gateways:
  - name: numa0
    endpoint: "[::1]:8080"
configs:
  - name: decap0
    method: modules.decap.controlplane.decapfb.v1.DecapService/UpdateConfig
    file: /etc/yanet2/decap.d/default.yaml
  - name: decap0
    method: /modules.decap.controlplane.decapfb.v1.DecapService/UpdateConfig
    file: /etc/yanet2/decap.d/other.yaml
`
	cfg := operator.DefaultConfig()
	err := xcfg.Decode([]byte(raw), cfg)
	require.ErrorContains(t, err, `config "decap0" is pushed twice`)
}

// Test_Config_RejectsDuplicateFunctions verifies that two functions
// sharing a name are refused at decode time.
func Test_Config_RejectsDuplicateFunctions(t *testing.T) {
	raw := `
name: decap
gateways:
  - name: numa0
    endpoint: "[::1]:8080"
configs:
  - name: decap0
    method: modules.decap.controlplane.decapfb.v1.DecapService/UpdateConfig
    file: /etc/yanet2/decap.d/default.yaml
functions:
  - name: fn:decap
    chains:
      - chain:
          name: default
          modules:
            - type: decap
              name: decap0
        weight: 1
  - name: fn:decap
    chains:
      - chain:
          name: other
          modules:
            - type: decap
              name: decap0
        weight: 1
`
	cfg := operator.DefaultConfig()
	err := xcfg.Decode([]byte(raw), cfg)
	require.ErrorContains(t, err, `function "fn:decap" is declared twice`)
}
