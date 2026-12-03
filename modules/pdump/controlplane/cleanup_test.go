package pdump_test

import (
	"cmp"
	"slices"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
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

// reservations returns the memory limits of the pdump agents that still
// hold memory, the latest first.
func (m *cleanupDataplane) reservations() []uint64 {
	for _, info := range m.Instance().Agents() {
		if info.Name == "pdump" {
			limits := make([]uint64, 0, len(info.Instances))
			for _, instance := range info.Instances {
				limits = append(limits, instance.MemoryLimit)
			}
			return limits
		}
	}
	return nil
}

// generation returns the published generation, released when the test
// ends.
func (m *cleanupDataplane) generation(t *testing.T) *zone.Generation {
	t.Helper()
	generation, err := m.Instance().Pin()
	require.NoError(t, err)
	t.Cleanup(generation.Release)
	return generation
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

// Test_CleanupStale_ClearsPredecessors verifies that manual and replayed
// captures and unused rings of earlier pdump agents disappear, returning
// every old arena reservation, on every restart.
func Test_CleanupStale_ClearsPredecessors(t *testing.T) {
	dataplane := newCleanupDataplane(t)
	for _, name := range []string{"manual", "operator"} {
		old := dataplane.attach(t, "pdump", pdumpArena)
		dataplane.publishRing(t, old, name)
		dataplane.publishCapture(t, old, name, name)
		dataplane.publishRing(t, old, name+"-unused")
	}
	require.Len(t, dataplane.reservations(), 2)
	freeBefore := shmalloc.FreeSize(&dataplane.Instance().Cp.BlockAllocator)

	for range 3 {
		owner := dataplane.attach(t, "pdump", pdumpArena)

		require.Empty(t, dataplane.cleanup(t, owner))

		require.Empty(t, dataplane.generation(t).Modules())
		for _, name := range []string{"manual", "manual-unused", "operator", "operator-unused", "live"} {
			require.False(t, dataplane.published(t, ringshm.ObjectType, name), "ring %q", name)
		}
		require.Equal(t, []uint64{uint64(pdumpArena)}, dataplane.reservations())
		require.GreaterOrEqual(t,
			shmalloc.FreeSize(&dataplane.Instance().Cp.BlockAllocator),
			freeBefore+uintptr(15*datasize.MB),
		)
		dataplane.publishRing(t, owner, "live")
		dataplane.publishCapture(t, owner, "live", "live")
	}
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

// Test_CleanupStale_PreservesFunctionShape verifies that only stale pdump
// positions disappear while chain identity, order, weights and pipelines
// survive.
func Test_CleanupStale_PreservesFunctionShape(t *testing.T) {
	dataplane := newCleanupDataplane(t)
	instance := dataplane.Instance()
	observer := dataplane.attach(t, "observer", 4*datasize.MB)
	old := dataplane.attach(t, "pdump", pdumpArena)
	dataplane.publishRing(t, old, "old-ring")
	dataplane.publishCapture(t, old, "old-capture", "old-ring")
	dataplane.publishRing(t, observer, "foreign-ring")
	dataplane.publishCapture(t, observer, "foreign-capture", "foreign-ring")
	forwardAgent := dataplane.attach(t, "forward", 4*datasize.MB)
	keep, err := forwardshm.NewConfig(
		forwardAgent, "keep", []forwardshm.ForwardRule{{Target: "keep", Counter: "keep"}},
	)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{keep}, dataplane.delivery()))
	err = cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{
		{Name: "function", Chains: []cpconfig.FunctionChainConfig{
			{Chain: cpconfig.ChainConfig{Name: "mixed", Modules: []cpconfig.ChainModuleConfig{
				{Type: "pdump", Name: "old-capture"}, {Type: "forward", Name: "keep"},
				{Type: "pdump", Name: "foreign-capture"}, {Type: "pdump", Name: "old-capture"},
			}}, Weight: 7},
			{Chain: cpconfig.ChainConfig{Name: "only", Modules: []cpconfig.ChainModuleConfig{
				{Type: "pdump", Name: "old-capture"},
			}}, Weight: 3},
			{Chain: cpconfig.ChainConfig{Name: "empty"}, Weight: 2},
		}},
		{Name: "unchanged", Chains: []cpconfig.FunctionChainConfig{
			{Chain: cpconfig.ChainConfig{Name: "foreign", Modules: []cpconfig.ChainModuleConfig{
				{Type: "pdump", Name: "foreign-capture"},
			}}, Weight: 9},
		}},
	}, dataplane.delivery())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "pipeline", Functions: []string{"function", "unchanged"}},
		{Name: "output"},
	}, dataplane.delivery()))

	dataplane.cleanup(t, dataplane.attach(t, "pdump", pdumpArena))

	// A device running the pipeline shows where its chains run; it comes
	// only now, as no device may run a chain naming one module twice.
	device, err := cpconfig.NewPlainDevice(observer, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "pipeline", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, dataplane.delivery()))
	generation := dataplane.generation(t)
	functions := generation.Functions()
	slices.SortFunc(functions, func(left, right zone.Function) int {
		return cmp.Compare(left.Name, right.Name)
	})
	require.Equal(t, []zone.Function{
		{Name: "function", Chains: []zone.FunctionChain{
			{Name: "mixed", Weight: 7, Modules: []zone.ChainModule{
				{Type: "forward", Name: "keep"}, {Type: "pdump", Name: "foreign-capture"},
			}},
			{Name: "only", Weight: 3, Modules: []zone.ChainModule{}},
			{Name: "empty", Weight: 2, Modules: []zone.ChainModule{}},
		}},
		{Name: "unchanged", Chains: []zone.FunctionChain{
			{Name: "foreign", Weight: 9, Modules: []zone.ChainModule{{Type: "pdump", Name: "foreign-capture"}}},
		}},
	}, functions)
	var positions []zone.ModulePosition
	for _, moduleType := range []string{"forward", "pdump"} {
		positions = slices.AppendSeq(positions, generation.ModulePositions(moduleType))
	}
	require.Equal(t, []zone.ModulePosition{
		{Device: "port0", Pipeline: "pipeline", Function: "function", Chain: "mixed", ModuleType: "forward", ModuleName: "keep"},
		{Device: "port0", Pipeline: "pipeline", Function: "function", Chain: "mixed", ModuleType: "pdump", ModuleName: "foreign-capture"},
		{Device: "port0", Pipeline: "pipeline", Function: "unchanged", Chain: "foreign", ModuleType: "pdump", ModuleName: "foreign-capture"},
	}, positions, "the pipeline runs both functions as before")
}

// Test_CleanupStale_RetainsForeignConsumerRing verifies that a non-pdump
// consumer protects its ring and old arena until a later startup can remove
// it.
func Test_CleanupStale_RetainsForeignConsumerRing(t *testing.T) {
	dataplane := newCleanupDataplane(t)
	instance := dataplane.Instance()
	old := dataplane.attach(t, "pdump", pdumpArena)
	dataplane.publishRing(t, old, "shared")
	dataplane.publishCapture(t, old, "old-capture", "shared")
	forwardAgent := dataplane.attach(t, "forward", 4*datasize.MB)
	foreign, err := forwardshm.NewConfig(
		forwardAgent, "consumer", []forwardshm.ForwardRule{{Target: "consumer", Counter: "consumer"}},
	)
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(foreign, ringshm.ObjectType, "shared")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{foreign}, dataplane.delivery()))

	for idx := range 2 {
		retained := dataplane.cleanup(t, dataplane.attach(t, "pdump", pdumpArena))

		require.Len(t, retained, 1)
		require.Equal(t, "shared", retained[0].Name)
		require.ErrorIs(t, retained[0].Err, cpconfig.ErrObjectLinked)
		require.True(t, dataplane.published(t, ringshm.ObjectType, "shared"))
		require.Len(t, dataplane.reservations(), 2)
		if idx == 1 {
			require.NoError(t, cpconfig.DeleteModule(instance, "forward", "consumer", dataplane.delivery()))
		}
	}

	require.Empty(t, dataplane.cleanup(t, dataplane.attach(t, "pdump", pdumpArena)))
	require.False(t, dataplane.published(t, ringshm.ObjectType, "shared"))
	require.Equal(t, []uint64{uint64(pdumpArena)}, dataplane.reservations())
}
