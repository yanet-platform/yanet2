//go:build linux && (amd64 || arm64)

package decision_test

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm/internal/decision"
)

// Test_ShareRuns_Boundaries verifies that two full blocks and a partial
// block share one sequence despite changes at different slots.
func Test_ShareRuns_Boundaries(t *testing.T) {
	const rule = 1<<24 + 1
	values := make([]uint32, 32+32+3)
	for idx := range values {
		values[idx] = math.MaxUint32
	}
	for idx := 1; idx < 31; idx++ {
		values[idx] = rule
	}
	values[32+14] = rule
	values[64+1] = rule

	require.Equal(t, []uint32{
		6, 1<<1 | 1<<31,
		6, 1<<14 | 1<<15,
		6, 1<<1 | 1<<2,
		math.MaxUint32, rule, math.MaxUint32,
	}, decision.ShareRuns(values))
}

// Test_ShareRuns_FullBlocks verifies that blocks with a change at every
// slot share a sequence only if every value agrees.
func Test_ShareRuns_FullBlocks(t *testing.T) {
	block := make([]uint32, 32)
	for idx := range block {
		block[idx] = uint32(idx)
	}
	values := slices.Repeat(block, 2)
	want := append([]uint32{4, 0xfffffffe, 4, 0xfffffffe}, block...)
	require.Equal(t, want, decision.ShareRuns(values))

	values[len(values)-1] = math.MaxUint32
	require.Equal(t, values, decision.ShareRuns(values))
}

// Test_ShareRuns_Dense verifies that a tie or expansion keeps the original
// lookup table.
func Test_ShareRuns_Dense(t *testing.T) {
	for _, values := range [][]uint32{
		nil, {1}, {1, 1, 1}, {0, 1, 2, 3, 4},
	} {
		require.Equal(t, values, decision.ShareRuns(values))
	}
}
