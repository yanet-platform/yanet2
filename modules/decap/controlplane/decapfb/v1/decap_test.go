package decapfb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	decapfb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decapfb/v1"
)

// Test_DecapRequests_Name verifies that each selector requires a valid
// UTF-8 name that fits the native buffer with its terminating NUL.
func Test_DecapRequests_Name(t *testing.T) {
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
			show := fbtest.Receive(decapfb.NewShowConfigRequest(tc.value))
			request, err := decapfb.NewUpdateConfigRequest(tc.value, nil, nil)
			require.NoError(t, err)
			update := fbtest.Receive(request)
			remove := fbtest.Receive(decapfb.NewDeleteConfigRequest(tc.value))
			for _, err := range []error{show.Validate(), update.Validate(), remove.Validate()} {
				if tc.message == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.message)
				}
			}
		})
	}

	require.EqualError(t, (*decapfb.ShowConfigRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*decapfb.UpdateConfigRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*decapfb.DeleteConfigRequest)(nil).Validate(), "name is required")
}
