//go:build linux && (amd64 || arm64)

package registry_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// Test_StrLookup_ProbeBoundary bounds key reads even when an empty slot is missing.
func Test_StrLookup_ProbeBoundary(t *testing.T) {
	var fixture struct {
		index  layout.StrIndex
		values [16]uint32
	}
	index := &fixture.index
	index.Capacity = uint32(len(fixture.values))
	index.Values.Set(&fixture.values[0])
	const key = "p"
	start := uint32(registry.FNV1a(key, 0)) % index.Capacity
	require.Equal(t, index.Capacity-1, start)
	for _, tc := range []struct {
		name string
		size uint32
		want uint32
	}{
		{"last_after_wrap", 3, 2},
		{"past_size", 2, registry.Invalid},
		{"empty", 0, registry.Invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index.Size = tc.size
			for idx := range fixture.values {
				fixture.values[idx] = registry.Invalid
			}
			fixture.values[start], fixture.values[0], fixture.values[1] = 0, 1, 2
			var reads uint32
			found := registry.StrLookup(index, key, 128, func(value uint32) []byte {
				reads++
				require.LessOrEqual(t, reads, tc.size)
				return []byte([]string{"a", "b", key}[value])
			})
			require.Equal(t, tc.want, found)
			require.Equal(t, tc.size, reads)
		})
	}
	t.Run("absent_key_is_not_an_empty_name", func(t *testing.T) {
		index.Size = 1
		for idx := range fixture.values {
			fixture.values[idx] = registry.Invalid
		}
		fixture.values[uint32(registry.FNV1a("", 0))%index.Capacity] = 0
		for _, key := range [][]byte{nil, {}} {
			calls := 0
			found := registry.StrLookup(index, "", 128, func(value uint32) []byte {
				calls++
				require.Zero(t, value)
				return key
			})
			require.Equal(t, 1, calls)
			if key == nil {
				require.EqualValues(t, registry.Invalid, found)
			} else {
				require.Zero(t, found)
			}
		}
	})
}
