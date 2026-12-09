package adapterpb_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	adapterpb "github.com/yanet-platform/yanet2/operators/bird-adapter/adapterpb/v1"
)

// Test_SetupConfigRequest_Validate verifies that a name and a valid import
// configuration are required before setup can proceed, while the deprecated
// source addresses are not.
func Test_SetupConfigRequest_Validate(t *testing.T) {
	validConfig := &adapterpb.ImportConfig{Sockets: []string{"bird.sock"}}
	validV4 := commonpb.NewIPv4Address(netip.MustParseAddr("10.0.0.1").As4())
	validV6 := commonpb.NewIPv6Address(netip.MustParseAddr("2001:db8::1").As16())

	cases := []struct {
		name    string
		request *adapterpb.SetupConfigRequest
		message string
	}{
		{
			name: "missing config",
			request: &adapterpb.SetupConfigRequest{
				Name:     "bird0",
				SourceV4: validV4,
				SourceV6: validV6,
			},
			message: "config is required",
		},
		{
			name: "no sockets",
			request: &adapterpb.SetupConfigRequest{
				Name:     "bird0",
				Config:   &adapterpb.ImportConfig{},
				SourceV4: validV4,
				SourceV6: validV6,
			},
			message: "config: sockets must contain at least one socket",
		},
		{
			name: "negative dump_threshold",
			request: &adapterpb.SetupConfigRequest{
				Name: "bird0",
				Config: &adapterpb.ImportConfig{
					Sockets:       []string{"bird.sock"},
					DumpThreshold: -1,
				},
				SourceV4: validV4,
				SourceV6: validV6,
			},
			message: "config: dump_threshold -1 must not be negative",
		},
		{
			name: "negative dump_timeout",
			request: &adapterpb.SetupConfigRequest{
				Name: "bird0",
				Config: &adapterpb.ImportConfig{
					Sockets:     []string{"bird.sock"},
					DumpTimeout: -1,
				},
				SourceV4: validV4,
				SourceV6: validV6,
			},
			message: "config: dump_timeout -1 must not be negative",
		},
		{
			name:    "nil request",
			message: "name is required",
		},
		{
			name: "all required fields present",
			request: &adapterpb.SetupConfigRequest{
				Name:   "bird0",
				Config: validConfig,
			},
		},
		{
			name: "deprecated sources still accepted",
			request: &adapterpb.SetupConfigRequest{
				Name:     "bird0",
				Config:   validConfig,
				SourceV4: validV4,
				SourceV6: validV6,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
