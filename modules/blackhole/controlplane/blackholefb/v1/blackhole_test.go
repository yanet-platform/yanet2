package blackholefb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	blackholefb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholefb/v1"
)

// Test_BlackholeRequests_Name verifies that each selector requires a valid
// UTF-8 name that fits the native buffer with its terminating NUL.
func Test_BlackholeRequests_Name(t *testing.T) {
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
			show := fbtest.Receive(blackholefb.NewShowConfigRequest(tc.value))
			update := fbtest.Receive(blackholefb.NewUpdateConfigRequest(tc.value))
			remove := fbtest.Receive(blackholefb.NewDeleteConfigRequest(tc.value))
			for _, err := range []error{show.Validate(), update.Validate(), remove.Validate()} {
				if tc.message == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.message)
				}
			}
		})
	}

	require.EqualError(t, (*blackholefb.ShowConfigRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*blackholefb.UpdateConfigRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*blackholefb.DeleteConfigRequest)(nil).Validate(), "name is required")
}
