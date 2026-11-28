package filter_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
)

// Test_MaxDeviceNameLen_MatchesFilterpb verifies that the filter device
// name bound matches the one the API validates names against, including
// its terminating byte.
func Test_MaxDeviceNameLen_MatchesFilterpb(t *testing.T) {
	require.Equal(t, filterpb.MaxDeviceNameLen, filter.MaxDeviceNameLen)
}
