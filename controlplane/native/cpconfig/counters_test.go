//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
)

// Test_RegisterCounter_RefusesNameItsFieldCannotHold verifies that a
// counter name C would cut short is refused before the registry is
// touched.
//
// The registry has no memory context, so any allocation from it would
// fault.
func Test_RegisterCounter_RefusesNameItsFieldCannotHold(t *testing.T) {
	for _, tc := range invalidNames(len(layout.Counter{}.Name)) {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cpconfig.RegisterCounter(&layout.CounterRegistry{}, tc.value, 1)
			require.ErrorIs(t, err, cpconfig.ErrInvalidName)
		})
	}
}

// Test_LookupCounter_RegisteredAndMissing verifies that lookup returns stable
// registry indexes and the public invalid sentinel.
func Test_LookupCounter_RegisteredAndMissing(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"blackhole"}})
	owner, err := agent.Attach(dataplane.Instance(), "lookup", 16<<20)
	require.NoError(t, err)
	module, err := cpconfig.NewBlackhole(owner, "lookup")
	require.NoError(t, err)
	for _, name := range []string{"packets", "bytes"} {
		index, err := cpconfig.RegisterCounter(&module.CounterRegistry, name, 1)
		require.NoError(t, err)
		require.Equal(t, index, cpconfig.LookupCounter(&module.CounterRegistry, name))
	}
	require.Equal(t, uint64(layout.CounterInvalid), cpconfig.LookupCounter(&module.CounterRegistry, "missing"))
	require.NoError(t, cpconfig.FreeBlackhole(module))
}

// Test_LookupCounter_RejectsAliasedNames verifies that invalid references cannot
// resolve a registered counter by truncating its name.
func Test_LookupCounter_RejectsAliasedNames(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"blackhole"}})
	owner, err := agent.Attach(dataplane.Instance(), "lookup", 16<<20)
	require.NoError(t, err)
	module, err := cpconfig.NewBlackhole(owner, "lookup")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cpconfig.FreeBlackhole(module)) })
	name := strings.Repeat("n", len(layout.Counter{}.Name)-1)
	index, err := cpconfig.RegisterCounter(&module.CounterRegistry, name, 1)
	require.NoError(t, err)
	require.Equal(t, index, cpconfig.LookupCounter(&module.CounterRegistry, name))
	_, err = cpconfig.RegisterCounter(&module.CounterRegistry, "short", 1)
	require.NoError(t, err)
	cases := []struct {
		name  string
		value string
	}{
		{name: "name exceeds its field", value: name + "x"},
		{name: "name contains NUL", value: "short\x00suffix"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, uint64(layout.CounterInvalid), cpconfig.LookupCounter(&module.CounterRegistry, tc.value))
		})
	}
}
