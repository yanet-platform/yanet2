package filter_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
)

// Test_MaxDeviceNameLen_MatchesAPI verifies that the filter device
// name bound matches the one the API validates names against, including
// its terminating byte.
func Test_MaxDeviceNameLen_MatchesAPI(t *testing.T) {
	require.Equal(t, commonfb.MaxDeviceNameLen, filter.MaxDeviceNameLen)
}
