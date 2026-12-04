//go:build linux && (amd64 || arm64)

package cpobject_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/controlplane/cpobject"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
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
