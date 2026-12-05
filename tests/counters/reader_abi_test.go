package counters_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

// Test_CounterTagLengths_MatchC verifies that the pure-Go counter-tag
// bounds match the fixed-size C buffers, including their terminating bytes.
func Test_CounterTagLengths_MatchC(t *testing.T) {
	require.Equal(t, ynpb.MaxCounterTagKeyLen, len(layout.CounterTag{}.Key))
	require.Equal(t, ynpb.MaxCounterTagValueLen, len(layout.CounterTag{}.Value))
}

// Test_CounterNameLen_MatchesC verifies that the pure-Go counter name bound
// matches the fixed-size C buffer, including its terminating byte.
func Test_CounterNameLen_MatchesC(t *testing.T) {
	require.Equal(t, commonpb.MaxCounterNameLen, len(layout.Counter{}.Name))
}
