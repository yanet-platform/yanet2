//go:build linux && (amd64 || arm64)

package cpobject_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/controlplane/cpobject"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// Test_Installed_FindsLinkedObject verifies that lookup reports the linked
// object and whether the caller owns it.
//
// A successor can find its predecessor's object. Configurations missing from
// the generation or lacking a link of the requested type yield no object.
func Test_Installed_FindsLinkedObject(t *testing.T) {
	fixture := newDataplane(t)
	earlier := fixture.attach(t, "owner")
	object := fixture.publishObject(t, earlier, "cfg0")
	fixture.publishModule(t, earlier, "cfg0", "cfg0")
	fixture.publishModule(t, earlier, "cfg1")
	later := fixture.attach(t, "owner")

	cases := []struct {
		name   string
		owner  *agent.Agent
		config string
		found  bool
		owned  bool
	}{
		{name: "no published configuration", owner: earlier, config: "cfg2"},
		{name: "configuration linking no object of the type", owner: earlier, config: "cfg1"},
		{name: "own object", owner: earlier, config: "cfg0", found: true, owned: true},
		{name: "superseded agent's object", owner: later, config: "cfg0", found: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installed, owned, ok, err := cpobject.Installed(tc.owner, "blackhole", tc.config, ringType)

			require.NoError(t, err)
			require.Equal(t, tc.found, ok, "found")
			require.Equal(t, tc.owned, owned, "owned")
			if tc.found {
				require.Same(t, object, installed, "the linked object")
			}
		})
	}
}

// Test_Installed_RejectsAliasedNames verifies that malformed module identities
// cannot resolve an existing module through a truncated or NUL-terminated key.
func Test_Installed_RejectsAliasedNames(t *testing.T) {
	fixture := newDataplane(t)
	owner := fixture.attach(t, "owner")
	fixture.publishObject(t, owner, "ring")
	name := strings.Repeat("n", len(layout.CpModule{}.Name)-1)
	fixture.publishModule(t, owner, name, "ring")
	fixture.publishModule(t, owner, "short", "ring")
	cases := []struct {
		name       string
		moduleType string
		moduleName string
	}{
		{name: "name exceeds its field", moduleType: "blackhole", moduleName: name + "x"},
		{name: "name contains NUL", moduleType: "blackhole", moduleName: "short\x00suffix"},
		{name: "type contains NUL", moduleType: "blackhole\x00suffix", moduleName: name},
		{name: "type exceeds its field", moduleType: strings.Repeat("t", len(layout.CpModule{}.Type)), moduleName: name},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			object, owned, ok, err := cpobject.Installed(owner, tc.moduleType, tc.moduleName, ringType)
			require.NoError(t, err)
			require.Nil(t, object)
			require.False(t, owned)
			require.False(t, ok)
		})
	}
}

// Test_Installed_SelectsFirstLink verifies that multiple links of the requested
// type resolve in their published order.
func Test_Installed_SelectsFirstLink(t *testing.T) {
	fixture := newDataplane(t)
	owner := fixture.attach(t, "owner")
	first := fixture.publishObject(t, owner, "first")
	fixture.publishObject(t, owner, "second")
	fixture.publishModule(t, owner, "cfg", "first", "second")
	object, owned, ok, err := cpobject.Installed(owner, "blackhole", "cfg", ringType)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, owned)
	require.Same(t, first, object)
}
