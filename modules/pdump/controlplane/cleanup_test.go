package pdump_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	pdump "github.com/yanet-platform/yanet2/modules/pdump/controlplane"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm/pdumptest"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// pdumpArena is the memory every pdump agent of the cleanup tests attaches
// with.
const pdumpArena = 16 * datasize.MB

// cleanupDataplane is a dataplane of one worker that loads pdump, forward,
// the ring and the plain device type, with its device "port0".
type cleanupDataplane struct {
	*nativetest.Dataplane
}

// newCleanupDataplane starts a cleanup dataplane with nothing published.
func newCleanupDataplane(t *testing.T) *cleanupDataplane {
	t.Helper()
	return &cleanupDataplane{Dataplane: nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{pdumpshm.ModuleType, "forward"},
		ObjectTypes: []string{ringshm.ObjectType},
		DeviceTypes: []string{"plain"},
	})}
}

// delivery returns the option that hands a publication to the workers.
func (m *cleanupDataplane) delivery() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// attach attaches an agent of the name, superseding an earlier one.
func (m *cleanupDataplane) attach(t *testing.T, name string, memory datasize.ByteSize) *agent.Agent {
	t.Helper()
	owner, err := agent.Attach(m.Instance(), name, uint64(memory))
	require.NoError(t, err)
	return owner
}

// publishRing publishes a ring of the name the owner builds, of the pdump
// minimum capacity.
func (m *cleanupDataplane) publishRing(t *testing.T, owner *agent.Agent, name string) {
	t.Helper()
	ring, err := ringshm.NewRing(owner, name, pdumpshm.MinRingCapacity, ringshm.DefaultPublishBatch)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(m.Instance(), []*layout.CpObject{ring.Object()}, m.delivery()))
}

// publishCapture publishes a pdump configuration of the name the owner
// builds, linked to the ring.
func (m *cleanupDataplane) publishCapture(t *testing.T, owner *agent.Agent, name, ring string) {
	t.Helper()
	module, err := pdumpshm.NewConfig(owner, name, pdumpshm.Config{
		Program: pdumptest.AcceptAll, Mode: pdumpshm.DefaultMode, Ring: ring,
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(m.Instance(), []*layout.CpModule{module}, m.delivery()))
}

// cleanup runs the startup cleanup for the owner and fails the test on
// its error.
func (m *cleanupDataplane) cleanup(t *testing.T, owner *agent.Agent) []pdump.RetainedRing {
	t.Helper()
	retained, err := pdump.CleanupStale(owner, m.delivery())
	require.NoError(t, err)
	return retained
}

// published reports whether the published generation holds a module or an
// object of the type and name.
func (m *cleanupDataplane) published(t *testing.T, kind, name string) bool {
	t.Helper()
	generation, err := m.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	if kind == ringshm.ObjectType {
		return generation.LookupObject(kind, name) != nil
	}
	return generation.LookupModule(kind, name) != nil
}

// Test_CleanupStale_SelectsOnlyPredecessorOwners verifies that only what
// an earlier agent of the owner's name published goes: the owner's own
// capture and ring, and those of an agent whose name only shares the
// prefix, stay.
func Test_CleanupStale_SelectsOnlyPredecessorOwners(t *testing.T) {
	dataplane := newCleanupDataplane(t)
	previous := dataplane.attach(t, "pdump", pdumpArena)
	dataplane.publishRing(t, previous, "previous")
	dataplane.publishCapture(t, previous, "previous", "previous")
	current := dataplane.attach(t, "pdump", pdumpArena)
	dataplane.publishRing(t, current, "current")
	dataplane.publishCapture(t, current, "current", "current")
	foreign := dataplane.attach(t, "pdump-foreign", pdumpArena)
	dataplane.publishRing(t, foreign, "foreign")
	dataplane.publishCapture(t, foreign, "foreign", "foreign")

	dataplane.cleanup(t, current)

	for _, name := range []string{"current", "foreign"} {
		require.True(t, dataplane.published(t, pdumpshm.ModuleType, name), "capture %q", name)
		require.True(t, dataplane.published(t, ringshm.ObjectType, name), "ring %q", name)
	}
	require.False(t, dataplane.published(t, pdumpshm.ModuleType, "previous"))
	require.False(t, dataplane.published(t, ringshm.ObjectType, "previous"))
}

// Test_CleanupStale_RefusesSupersededOwner verifies that an agent a later
// attach of its name superseded removes nothing.
//
// The superseded agent publishes a ring, so a generation holds its memory.
func Test_CleanupStale_RefusesSupersededOwner(t *testing.T) {
	dataplane := newCleanupDataplane(t)
	previous := dataplane.attach(t, "pdump", pdumpArena)
	dataplane.publishRing(t, previous, "previous")
	superseded := dataplane.attach(t, "pdump", pdumpArena)
	dataplane.publishRing(t, superseded, "superseded")
	dataplane.attach(t, "pdump", pdumpArena)

	_, err := pdump.CleanupStale(superseded, dataplane.delivery())

	require.ErrorIs(t, err, cpconfig.ErrSupersededOwner)
	require.True(t, dataplane.published(t, ringshm.ObjectType, "previous"))
}
