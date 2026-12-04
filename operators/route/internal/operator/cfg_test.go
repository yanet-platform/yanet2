package operator_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/operators/route/internal/operator"
)

// Test_ShippedDefaultConfig_NoUnknownKeys guards the shipped default config
// against a key that matches no field in operator.Config.
func Test_ShippedDefaultConfig_NoUnknownKeys(t *testing.T) {
	data, err := os.ReadFile("../../etc/yanet2/yanet-route-operator-default.yaml")
	require.NoError(t, err)
	require.NoError(t, xcfg.CheckKnownKeys[operator.Config](data))
}

// Test_ShippedDefaultConfig_OmittedServerEndpointUsesEphemeralPort verifies
// that the shipped file inherits the loopback port-zero listener endpoint.
func Test_ShippedDefaultConfig_OmittedServerEndpointUsesEphemeralPort(t *testing.T) {
	config, err := xcfg.LoadConfig[operator.Config](
		"../../etc/yanet2/yanet-route-operator-default.yaml",
	)
	require.NoError(t, err)
	require.Equal(t, "[::1]:0", config.Server.Endpoint.Unwrap())
}

// Test_Config_LoadRejectsEmptyLinkMapDevice verifies that an explicit empty
// mapped device fails configuration loading with a field-labelled error.
func Test_Config_LoadRejectsEmptyLinkMapDevice(t *testing.T) {
	data := fmt.Sprintf(`gateways:
  - name: numa0
    endpoint: "[::1]:8080"
link_map:
  eth0: %q
`, "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	_, err := xcfg.LoadConfig[operator.Config](path)
	require.EqualError(t, err, `failed to parse config file: link_map["eth0"] is required`)
}

// Test_Config_LoadRejectsInvalidStaticNeighbourDevice verifies that invalid
// static egress devices fail configuration loading with indexed field errors.
func Test_Config_LoadRejectsInvalidStaticNeighbourDevice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		device  string
		message string
	}{
		{
			name:    "empty device",
			device:  "",
			message: "failed to parse config file: static.neighbours[0]: device is required",
		},
		{
			name:    "device with embedded NUL",
			device:  "eth\x00backup",
			message: "failed to parse config file: static.neighbours[0]: device must not contain NUL",
		},
		{
			name:    "device at buffer length",
			device:  strings.Repeat("a", commonpb.MaxDeviceNameLen),
			message: "failed to parse config file: static.neighbours[0]: device must be shorter than 80 bytes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf(
				`gateways:
  - name: numa0
    endpoint: "[::1]:8080"
static:
  neighbours:
    - next_hop: 203.0.113.1
      link_addr: 02:00:00:00:00:01
      hardware_addr: 02:00:00:00:00:02
      device: %q
`,
				tc.device,
			)
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			_, err := xcfg.LoadConfig[operator.Config](path)
			require.EqualError(t, err, tc.message)
		})
	}
}

// Test_Config_LoadMPLSSources verifies that the MPLS sources load together,
// that leaving both out disables MPLS publication, and that a source of the
// wrong family or a lone source fails with a field-labelled error.
func Test_Config_LoadMPLSSources(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mpls    string
		enabled bool
		message string
	}{
		{
			name: "both sources",
			mpls: `mpls:
  source_v4: 192.0.2.254
  source_v6: "2001:db8::fe"
`,
			enabled: true,
		},
		{
			name: "no sources",
		},
		{
			name: "lone v4 source",
			mpls: `mpls:
  source_v4: 192.0.2.254
`,
			message: `failed to parse config file: mpls: source_v6 "invalid IP" is not a pure IPv6 address`,
		},
		{
			name: "v6 source of the wrong family",
			mpls: `mpls:
  source_v4: 192.0.2.254
  source_v6: 192.0.2.253
`,
			message: `failed to parse config file: mpls: source_v6 "192.0.2.253" is not a pure IPv6 address`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := `gateways:
  - name: numa0
    endpoint: "[::1]:8080"
` + tc.mpls
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			config, err := xcfg.LoadConfig[operator.Config](path)
			if tc.message != "" {
				require.EqualError(t, err, tc.message)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.enabled, config.MPLS.Enabled())
		})
	}
}
