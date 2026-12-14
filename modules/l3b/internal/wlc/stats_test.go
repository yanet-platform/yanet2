package wlc_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/wlc"
)

// Test_Build_InvalidStatistics verifies that an inconsistent continuation
// cannot wrap a cell count or damage the prior lookup.
func Test_Build_InvalidStatistics(t *testing.T) {
	keys := []string{"a", "b"}
	for _, fault := range []string{"underflow", "overflow", "empty"} {
		t.Run(fault, func(t *testing.T) {
			weights := []uint32{1, 0}
			if fault == "empty" {
				weights[0] = 0
			}
			previous, _, err := wlc.Build(nil, keys, weights)
			require.NoError(t, err)
			state := previous.Snapshot()
			switch fault {
			case "underflow":
				state.Counts[0] = 0
			case "overflow":
				state.Counts[1] = math.MaxUint32
			case "empty":
				state.InvalidCells = 0
			}
			previous = previous.WithStatistics(state.Counts, state.InvalidCells)
			next, ring, err := wlc.Build(previous, keys, []uint32{0, 1})
			require.Error(t, err)
			require.Nil(t, next)
			require.Nil(t, ring)
			require.Equal(t, state.Lookup, previous.Snapshot().Lookup)
		})
	}
}
