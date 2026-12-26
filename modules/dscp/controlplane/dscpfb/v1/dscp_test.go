package dscpfb_test

import (
	"net/netip"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	dscpfb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpfb/v1"
)

// Test_DscpRequests_Name verifies that every selector requires a valid
// UTF-8 name that fits the native buffer with a terminating NUL.
func Test_DscpRequests_Name(t *testing.T) {
	for _, tc := range []struct {
		name, value, message string
	}{
		{"empty name", "", "name is required"},
		{"embedded NUL", "a\x00b", "name must not contain NUL"},
		{"invalid UTF-8", "\xff", "name must be valid UTF-8"},
		{"last usable byte", strings.Repeat("a", 79), ""},
		{"no room for NUL", strings.Repeat("é", 40), "name must be shorter than 80 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			show := fbtest.Receive(dscpfb.NewShowConfigRequest(tc.value))
			request, err := dscpfb.NewUpdateConfigRequest(tc.value, dscpfb.Settings{})
			require.NoError(t, err)
			update := fbtest.Receive(request)
			remove := fbtest.Receive(dscpfb.NewDeleteConfigRequest(tc.value))
			for _, err := range []error{show.Validate(), update.Validate(), remove.Validate()} {
				if tc.message == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.message)
				}
			}
		})
	}
	require.EqualError(t, (*dscpfb.ShowConfigRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*dscpfb.UpdateConfigRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*dscpfb.DeleteConfigRequest)(nil).Validate(), "name is required")
}

// Test_UpdateConfigRequest_Validate verifies that a whole configuration is
// required and marking limits apply before narrowing either value to a byte.
func Test_UpdateConfigRequest_Validate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		config  *dscpfb.ConfigT
		message string
	}{
		{"absent configuration", nil, "config is required"},
		{"omitted marking", &dscpfb.ConfigT{}, ""},
		{"zero marking", &dscpfb.ConfigT{DscpConfig: &dscpfb.DscpConfigT{}}, ""},
		{"both limits", &dscpfb.ConfigT{DscpConfig: &dscpfb.DscpConfigT{Flag: 2, Mark: 63}}, ""},
		{
			"flag above limit", &dscpfb.ConfigT{DscpConfig: &dscpfb.DscpConfigT{Flag: 3}},
			"config: dscp_config: flag 3 must be in range 0..2",
		},
		{
			"mark above limit", &dscpfb.ConfigT{DscpConfig: &dscpfb.DscpConfigT{Mark: 64}},
			"config: dscp_config: mark 64 must be in range 0..63",
		},
		{
			"flag overflows a byte", &dscpfb.ConfigT{DscpConfig: &dscpfb.DscpConfigT{Flag: 256}},
			"config: dscp_config: flag 256 must be in range 0..2",
		},
		{
			"mark overflows a byte", &dscpfb.ConfigT{DscpConfig: &dscpfb.DscpConfigT{Mark: 256}},
			"config: dscp_config: mark 256 must be in range 0..63",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(128)
			request := dscpfb.UpdateConfigRequestT{Name: "mark", Config: tc.config}
			builder.Finish(request.Pack(builder))
			update := fbtest.Receive(xgrpc.TakeFlatBuffer[dscpfb.UpdateConfigRequest](builder))
			err := update.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_NewUpdateConfigRequest_InvalidFamily verifies that an address cannot
// silently move to the other family or become a default route.
func Test_NewUpdateConfigRequest_InvalidFamily(t *testing.T) {
	ipv4 := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	ipv6 := []netip.Prefix{netip.MustParsePrefix("::ffff:192.0.2.0/120")}
	for _, tc := range []struct {
		field    string
		settings dscpfb.Settings
	}{
		{"source_prefixes4", dscpfb.Settings{SourcePrefixes4: ipv6}},
		{"source_prefixes6", dscpfb.Settings{SourcePrefixes6: ipv4}},
		{"destination_prefixes4", dscpfb.Settings{DestinationPrefixes4: ipv6}},
		{"destination_prefixes6", dscpfb.Settings{DestinationPrefixes6: ipv4}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			_, err := dscpfb.NewUpdateConfigRequest("mark", tc.settings)
			require.ErrorContains(t, err, tc.field+"[0]")
		})
	}
}
