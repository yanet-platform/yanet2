package forwardfb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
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
				fbtest.Receive(forwardfb.NewUpdateConfigRequest(tc.value, nil)),
				fbtest.Receive(forwardfb.NewShowConfigRequest(tc.value)),
				fbtest.Receive(forwardfb.NewDeleteConfigRequest(tc.value)),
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

// Test_UpdateConfigRequest_Rule verifies that validation identifies the
// offending rule and nested field, even when the previous rule is valid.
func Test_UpdateConfigRequest_Rule(t *testing.T) {
	for _, tc := range []struct {
		name    string
		action  *forwardfb.ActionT
		device  string
		problem string
	}{
		{"missing action", nil, "", "action is required"},
		{"empty target and counter", &forwardfb.ActionT{}, "", ""},
		{"invalid target", &forwardfb.ActionT{Target: "\xff"}, "", "action: target"},
		{"target with NUL", &forwardfb.ActionT{Target: "a\x00b"}, "", "action: target"},
		{"long target", &forwardfb.ActionT{Target: strings.Repeat("a", 80)}, "", "action: target"},
		{"invalid counter", &forwardfb.ActionT{Counter: "\xff"}, "", "action: counter"},
		{"counter with NUL", &forwardfb.ActionT{Counter: "a\x00b"}, "", "action: counter"},
		{"long counter", &forwardfb.ActionT{Counter: strings.Repeat("x", 128)}, "", "action: counter"},
		{"negative mode", &forwardfb.ActionT{Mode: -1}, "", "action: mode"},
		{"undeclared mode", &forwardfb.ActionT{Mode: 257}, "", "action: mode"},
		{"invalid device", &forwardfb.ActionT{}, "\xff", "devices[1]: name"},
		{"device with NUL", &forwardfb.ActionT{}, "a\x00b", "devices[1]: name"},
		{"long device", &forwardfb.ActionT{}, strings.Repeat("x", 80), "devices[1]: name"},
		{"largest names", &forwardfb.ActionT{Target: strings.Repeat("x", 79), Counter: strings.Repeat("x", 127)}, strings.Repeat("x", 79), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := fbtest.Receive(forwardfb.NewUpdateConfigRequest("test", []*forwardfb.RuleT{
				{Action: &forwardfb.ActionT{Mode: forwardfb.ForwardModeIN}},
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
