//go:build linux && (amd64 || arm64)

package deviceglob_test

import (
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/classify/deviceglob"
)

// Test_CompileDeviceSelectors_Overlap verifies that only reachable
// intersections get IDs, including an exact match within two globs.
func Test_CompileDeviceSelectors_Overlap(t *testing.T) {
	selectors, err := deviceglob.CompileDeviceSelectors([]string{"kni0.*", "*.802", "kni0.802"})
	require.NoError(t, err)
	require.Equal(t, []deviceglob.DeviceClass{{}, {1}, {2}, {3}, {7}}, selectors.Classes)
	require.Equal(t, []uint32{1, 3, 4}, selectors.IDs(0))
	require.Equal(t, []uint32{2, 3, 4}, selectors.IDs(1))
	require.Equal(t, []uint32{4}, selectors.IDs(2))
}

// Test_CompileDeviceSelectors_Length verifies that intersections past
// the last possible byte of a logical name are unreachable.
func Test_CompileDeviceSelectors_Length(t *testing.T) {
	for size, classes := range map[int]int{39: 4, 40: 3} {
		selectors, err := deviceglob.CompileDeviceSelectors([]string{strings.Repeat("a", 40) + "*", "*" + strings.Repeat("b", size)})
		require.NoError(t, err)
		require.Len(t, selectors.Classes, classes)
	}
}

// Test_CompileDeviceSelectors_Invalid verifies that malformed patterns
// and exponential state growth fail during compilation.
func Test_CompileDeviceSelectors_Invalid(t *testing.T) {
	for _, pattern := range []string{"", "[", "[]", "[^]", "[b-a]", "\\", "[a\\", "a\x00", "*a" + strings.Repeat("?", 15)} {
		_, err := deviceglob.CompileDeviceSelectors([]string{pattern})
		require.ErrorIs(t, err, deviceglob.ErrInvalidSelector, pattern)
	}
}

// Test_Pattern_Matches verifies that binding agrees with an independent
// matcher and always lands in a class discovered at compile time.
func Test_Pattern_Matches(t *testing.T) {
	names := []string{"*", "a**b", "a?", "[a-b]*a", "[^a]", "*a*b*", "*ab?", `\*`, "a", "b*"}
	selectors, err := deviceglob.CompileDeviceSelectors(names)
	require.NoError(t, err)
	var visit func(string)
	visit = func(input string) {
		var set deviceglob.DeviceClass
		for idx, name := range names {
			expected, err := path.Match(name, input)
			require.NoError(t, err)
			if selectors.Patterns[idx].Matches([]byte(input)) != expected {
				t.Fatalf("%q on %q: want %v", name, input, expected)
			}
			if expected {
				set[idx/8] |= 1 << (idx % 8)
			}
		}
		require.True(t, slices.Contains(selectors.Classes, set), input)
		if len(input) < 5 {
			for _, value := range []string{"a", "b", "*"} {
				visit(input + value)
			}
		}
	}
	visit("")
}
