package mirrorfb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	mirrorfb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorfb/v1"
)

// Test_Requests_Name verifies that all named operations apply the same
// byte limit and reject malformed strings before publication.
func Test_Requests_Name(t *testing.T) {
	for _, tc := range []struct {
		name, value, problem string
	}{
		{"empty", "", "required"},
		{"embedded NUL", "a\x00b", "NUL"},
		{"invalid encoding", "\xff", "UTF-8"},
		{"maximum length", strings.Repeat("x", 79), ""},
		{"multibyte overflow", strings.Repeat("я", 40), "80 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := []interface{ Validate() error }{
				fbtest.Receive(mirrorfb.NewUpdateConfigRequest(tc.value, []*mirrorfb.RuleT{{Action: &mirrorfb.ActionT{}}})),
				fbtest.Receive(mirrorfb.NewShowConfigRequest(tc.value)),
				fbtest.Receive(mirrorfb.NewDeleteConfigRequest(tc.value)),
			}
			for _, request := range requests {
				if tc.problem == "" {
					require.NoError(t, request.Validate())
				} else {
					require.ErrorContains(t, request.Validate(), tc.problem)
				}
			}
		})
	}
}

// Test_UpdateConfigRequest_EmptyRules verifies that a named update
// cannot publish an empty mirror configuration.
func Test_UpdateConfigRequest_EmptyRules(t *testing.T) {
	request := fbtest.Receive(mirrorfb.NewUpdateConfigRequest("test", nil))
	require.ErrorContains(t, request.Validate(), "at least one rule")
}

// Test_UpdateConfigRequest_Rule verifies that validation identifies the
// offending rule and nested field, even when the previous rule is valid.
func Test_UpdateConfigRequest_Rule(t *testing.T) {
	for _, tc := range []struct {
		name    string
		action  *mirrorfb.ActionT
		device  string
		problem string
	}{
		{"missing action", nil, "", "action is required"},
		{"empty target and counter", &mirrorfb.ActionT{}, "", ""},
		{"invalid target", &mirrorfb.ActionT{Target: "\xff"}, "", "action: target"},
		{"target with NUL", &mirrorfb.ActionT{Target: "a\x00b"}, "", "action: target"},
		{"long target", &mirrorfb.ActionT{Target: strings.Repeat("a", 80)}, "", "action: target"},
		{"invalid counter", &mirrorfb.ActionT{Counter: "\xff"}, "", "action: counter"},
		{"counter with NUL", &mirrorfb.ActionT{Counter: "a\x00b"}, "", "action: counter"},
		{"long counter", &mirrorfb.ActionT{Counter: strings.Repeat("x", 128)}, "", "action: counter"},
		{"negative mode", &mirrorfb.ActionT{Mode: -1}, "", "action: mode"},
		{"undeclared mode", &mirrorfb.ActionT{Mode: 257}, "", "action: mode"},
		{"invalid device", &mirrorfb.ActionT{}, "\xff", "devices[1]: name"},
		{"device with NUL", &mirrorfb.ActionT{}, "a\x00b", "devices[1]: name"},
		{"long device", &mirrorfb.ActionT{}, strings.Repeat("x", 80), "devices[1]: name"},
		{"largest names", &mirrorfb.ActionT{Target: strings.Repeat("x", 79), Counter: strings.Repeat("x", 127)}, strings.Repeat("x", 79), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := fbtest.Receive(mirrorfb.NewUpdateConfigRequest("test", []*mirrorfb.RuleT{
				{Action: &mirrorfb.ActionT{Mode: mirrorfb.MirrorModeIN}},
				{Action: tc.action, Devices: []*filterfb.DeviceT{{Name: "port0"}, {Name: tc.device}}},
			}))
			if tc.problem == "" {
				require.NoError(t, request.Validate())
			} else {
				require.ErrorContains(t, request.Validate(), "rules[1]: "+tc.problem)
			}
		})
	}
}
