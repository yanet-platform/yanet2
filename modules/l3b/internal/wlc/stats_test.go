package wlc

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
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
			previous, _, err := Build(nil, keys, weights)
			require.NoError(t, err)
			switch fault {
			case "underflow":
				previous.counts[0] = 0
			case "overflow":
				previous.counts[1] = math.MaxUint32
			case "empty":
				previous.invalidCells = 0
			}
			before := slices.Clone(previous.lookup)
			next, ring, err := Build(previous, keys, []uint32{0, 1})
			require.Error(t, err)
			require.Nil(t, next)
			require.Nil(t, ring)
			require.Equal(t, before, previous.lookup)
		})
	}
}
