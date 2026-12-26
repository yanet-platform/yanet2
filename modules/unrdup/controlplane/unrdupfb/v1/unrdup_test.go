package unrdupfb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	unrdupfb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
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
				fbtest.Receive(unrdupfb.NewUpdateConfigRequest(tc.value, &unrdupfb.ConfigT{}, nil)),
				fbtest.Receive(unrdupfb.NewShowConfigRequest(tc.value, true)),
				fbtest.Receive(unrdupfb.NewDeleteConfigRequest(tc.value, append([]byte{1}, make([]byte, 31)...))),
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

// Test_UpdateConfigRequest_MissingConfig verifies that clearing the service
// list requires an explicit configuration table.
func Test_UpdateConfigRequest_MissingConfig(t *testing.T) {
	request := fbtest.Receive(unrdupfb.NewUpdateConfigRequest("test", nil, nil))
	require.ErrorContains(t, request.Validate(), "config is required")
}
