package nat64s_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/modules/nat64s/bindings/go/cnat64s"
	"github.com/yanet-platform/yanet2/modules/nat64s/controlplane"
	fwstatemap "github.com/yanet-platform/yanet2/objects/fwstate/controlplane"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
)

// newTestAgent provides an agent on a dataplane that has the nat64s module
// and the nat64 map object type loaded, with the harness it serves.
func newTestAgent(t *testing.T) (*dataplaneut.Harness, *ffi.Agent) {
	t.Helper()

	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(64 * datasize.MB),
		DPMemory:      uint64(4 * datasize.MB),
		WorkerCount:   1,
		Modules:       []string{"nat64s"},
		ObjectsToLoad: []string{"nat64state_map"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	agent, err := harness.SharedMemory().AgentAttach(
		"nat64s-registry-test",
		0,
		16*datasize.MB,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })
	return harness, agent
}

// createSessionMap creates a small session map through the fwstate map
// service, as a deployment does.
//
// The service is the native control plane's: it takes the native view of
// the agent the cgo module attached, and hands its publications to the
// harness's workers.
func createSessionMap(t *testing.T, harness *dataplaneut.Harness, agent *ffi.Agent, name string) {
	t.Helper()

	maps := fwstatemap.NewFWStateMapService(
		harness.NativeAgent(t, agent),
		fwstatemap.WithUpdateOptions(cpconfig.WithDelivery(harness.NativeDelivery(t))),
	)
	_, err := maps.CreateMap(
		t.Context(),
		&fwstatemappb.CreateMapRequest{
			Name:             name,
			Kind:             fwstatemappb.Kind_NAT64,
			IndexSize:        1024,
			ExtraBucketCount: 64,
		},
	)
	require.NoError(t, err)
}

// linkingConfig is a whole config linking the named map, and nothing else.
func linkingConfig(name string) *nat64s.NAT64sConfig {
	return &nat64s.NAT64sConfig{MapName: name}
}

// Test_MapRegistry_Acquire_BindsConfigToItsMap verifies that reserving a
// map for a config binds the config to it in flight until every matching
// release has run.
func Test_MapRegistry_Acquire_BindsConfigToItsMap(t *testing.T) {
	_, agent := newTestAgent(t)
	registry := nat64s.NewMapRegistry(agent)

	require.NoError(t, registry.Acquire("t0", "sessions"))
	require.Equal(t, "sessions", registry.MapOf("t0"))

	require.NoError(t, registry.Acquire("t0", "sessions"))
	registry.Release("t0", "sessions")
	require.Equal(t, "sessions", registry.MapOf("t0"), "the second in-flight reservation must remain held")

	registry.Release("t0", "sessions")
	require.Empty(t, registry.MapOf("t0"))
}

// Test_MapRegistry_Acquire_RefusesSecondConfig verifies that a map bound
// to one config is refused for another: its tables hold the sessions of
// exactly one instance.
func Test_MapRegistry_Acquire_RefusesSecondConfig(t *testing.T) {
	_, agent := newTestAgent(t)
	registry := nat64s.NewMapRegistry(agent)
	require.NoError(t, registry.Acquire("t0", "sessions"))

	err := registry.Acquire("t1", "sessions")
	require.ErrorIs(t, err, nat64s.ErrMapReserved)
	require.ErrorIs(t, err, ffi.ErrFailedPrecondition)
	require.ErrorContains(t, err, `"sessions" is linked by config "t0"`)

	// The refusal leaves the holder bound, and the map is free again
	// once the holder lets go. A release by a config that does not hold
	// the map unbinds nobody.
	require.Equal(t, "sessions", registry.MapOf("t0"))
	require.Empty(t, registry.MapOf("t1"))
	registry.Release("t1", "sessions")
	err = registry.Acquire("t2", "sessions")
	require.ErrorIs(t, err, nat64s.ErrMapReserved)
	registry.Release("t0", "sessions")

	require.NoError(t, registry.Acquire("t1", "sessions"))
	require.Equal(t, "sessions", registry.MapOf("t1"))
}

// Test_MapRegistry_Acquire_RefusesTheMapOfAPublishedConfig verifies that
// a map a published config links is refused for another config, whoever
// published the linking one: a control plane that starts over holds no
// record of the configs its predecessor published, and the published
// configuration stands in for them.
//
// The restarted registry reads the holder's name, so the refusal names
// it; with the config gone, the map is free again.
func Test_MapRegistry_Acquire_RefusesTheMapOfAPublishedConfig(t *testing.T) {
	harness, agent := newTestAgent(t)
	createSessionMap(t, harness, agent, "sessions")

	// The earlier control plane publishes a config on the map.
	earlier := nat64s.NewMapRegistry(agent)
	backend := nat64s.NewBackend(agent, earlier)
	_, err := backend.Update("t0", linkingConfig("sessions"))
	require.NoError(t, err)

	// The restarted control plane: an empty registry over the same agent.
	registry := nat64s.NewMapRegistry(agent)
	err = registry.Acquire("t1", "sessions")
	require.ErrorIs(t, err, nat64s.ErrMapReserved)
	require.ErrorContains(t, err, `"sessions" is linked by config "t0"`)
	require.Empty(t, registry.MapOf("t1"))

	// A map the published config does not link is not held by it.
	require.NoError(t, registry.Acquire("t1", "unlinked"))
	registry.Release("t1", "unlinked")

	// A config re-published under the name of an earlier one replaces it:
	// that link is its own, and is not refused.
	require.NoError(t, registry.Acquire("t0", "sessions"))
	registry.Release("t0", "sessions")

	require.NoError(t, backend.Delete("t0"))

	require.NoError(t, registry.Acquire("t1", "sessions"))
}

// Test_Backend_Update_MissingMapFailsThePublish verifies that a config
// naming a map nobody created is refused as a failed precondition naming
// the map: the module creates no map, and a config linking none would
// leave the dataplane with nothing to translate through.
func Test_Backend_Update_MissingMapFailsThePublish(t *testing.T) {
	harness, agent := newTestAgent(t)
	registry := nat64s.NewMapRegistry(agent)

	_, err := nat64s.NewBackend(agent, registry).Update(
		"t0", linkingConfig("sessions"),
	)
	require.ErrorIs(t, err, ffi.ErrFailedPrecondition)
	require.ErrorContains(t, err, "nat64state_map:sessions")

	// The refused config holds no map, and publishes nothing.
	require.Empty(t, registry.MapOf("t0"))
	require.ErrorIs(
		t, agent.DeleteModuleConfig("nat64s", "t0"), ffi.ErrNotFound,
	)

	// The map created, the same config publishes.
	createSessionMap(t, harness, agent, "sessions")
	_, err = nat64s.NewBackend(agent, registry).Update(
		"t0", linkingConfig("sessions"),
	)
	require.NoError(t, err)
}

// Test_Backend_Update_FailedPublishGivesReservationBack verifies that a
// config whose publish fails is left holding no map it did not hold: the
// reservation the update took is given back, so another config may take
// the map.
func Test_Backend_Update_FailedPublishGivesReservationBack(t *testing.T) {
	harness, agent := newTestAgent(t)
	createSessionMap(t, harness, agent, "sessions")
	registry := nat64s.NewMapRegistry(agent)

	// A prefix of the wrong length fails the config's build.
	_, err := nat64s.NewBackend(agent, registry).Update("t0", &nat64s.NAT64sConfig{
		Prefixes: [][]byte{{0x00, 0x64, 0xff, 0x9b}},
		MapName:  "sessions",
	})
	require.Error(t, err)
	require.Empty(t, registry.MapOf("t0"))

	err = registry.Acquire("t1", "sessions")
	require.NoError(t, err, "the map of the failed config must be free")
}

// Test_Backend_Update_FailedPublishKeepsTheMapTheConfigHeld verifies that
// a config whose re-publish fails keeps the map it was published with.
func Test_Backend_Update_FailedPublishKeepsTheMapTheConfigHeld(t *testing.T) {
	harness, agent := newTestAgent(t)
	createSessionMap(t, harness, agent, "sessions")
	registry := nat64s.NewMapRegistry(agent)
	backend := nat64s.NewBackend(agent, registry)

	_, err := backend.Update("t0", linkingConfig("sessions"))
	require.NoError(t, err)

	_, err = backend.Update("t0", &nat64s.NAT64sConfig{
		Prefixes: [][]byte{{0x00, 0x64, 0xff, 0x9b}},
		MapName:  "sessions",
	})
	require.Error(t, err)

	require.Empty(t, registry.MapOf("t0"), "no in-flight reservation may linger after a failed update")
	err = registry.Acquire("t1", "sessions")
	require.ErrorIs(t, err, nat64s.ErrMapReserved)
	require.ErrorContains(t, err, `"sessions" is linked by config "t0"`)
}

// Test_Backend_Update_MovingConfigHoldsTheNewMapAlone verifies that a
// config moved to another map holds the new one alone once the move is
// published: the map it left is free for the next config.
func Test_Backend_Update_MovingConfigHoldsTheNewMapAlone(t *testing.T) {
	harness, agent := newTestAgent(t)
	createSessionMap(t, harness, agent, "first")
	createSessionMap(t, harness, agent, "second")
	registry := nat64s.NewMapRegistry(agent)
	backend := nat64s.NewBackend(agent, registry)

	_, err := backend.Update("t0", linkingConfig("first"))
	require.NoError(t, err)
	_, err = backend.Update("t0", linkingConfig("second"))
	require.NoError(t, err)

	err = registry.Acquire("t1", "first")
	require.NoError(t, err, "the map the config left must be free")
	err = registry.Acquire("t2", "second")
	require.ErrorIs(t, err, nat64s.ErrMapReserved)
}

// Test_Backend_Delete_DropsTheReservation verifies that deleting a config
// drops its map link, and leaves the map itself where it is.
func Test_Backend_Delete_DropsTheReservation(t *testing.T) {
	harness, agent := newTestAgent(t)
	createSessionMap(t, harness, agent, "sessions")
	registry := nat64s.NewMapRegistry(agent)
	backend := nat64s.NewBackend(agent, registry)

	_, err := backend.Update("t0", linkingConfig("sessions"))
	require.NoError(t, err)
	require.NoError(t, backend.Delete("t0"))
	require.Empty(t, registry.MapOf("t0"))

	require.NoError(t, registry.Acquire("t1", "sessions"))

	// The map outlives the config: the dataplane still holds it.
	require.NoError(t, agent.DeleteObject("nat64state_map", "sessions"))
}

// linkingModule builds a module config linking the named map, as the
// backend publishes one.
func linkingModule(t *testing.T, agent *ffi.Agent, name, mapName string) *cnat64s.ModuleConfig {
	t.Helper()
	module, err := cnat64s.NewModuleConfig(agent, name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = module.Free() })
	require.NoError(t, module.Update(cnat64s.ModuleUpdate{MapName: mapName}))
	return module
}

// Test_ModuleConfig_Publish_RefusesASecondConfigOnTheMap verifies that the
// publication itself refuses a config whose session map another module
// config links in the generation about to be installed, naming the
// holder.
//
// Two control planes may each reserve a map before either publishes: the
// reservation reads the published configuration, and the one to publish
// later is the one that gives. A config re-published under the holder's
// own name replaces it and is not refused.
func Test_ModuleConfig_Publish_RefusesASecondConfigOnTheMap(t *testing.T) {
	harness, agent := newTestAgent(t)
	createSessionMap(t, harness, agent, "sessions")

	first := linkingModule(t, agent, "t0", "sessions")
	require.NoError(t, first.Publish(agent))

	second := linkingModule(t, agent, "t1", "sessions")
	err := second.Publish(agent)
	require.ErrorIs(t, err, cerrors.FailedPrecondition)
	require.ErrorContains(t, err, "session map 'sessions' is linked by module 'nat64s:t0'")

	// The same name replaces the holder: the link is its own.
	again := linkingModule(t, agent, "t0", "sessions")
	require.NoError(t, again.Publish(agent))

	// A config linking no map is published like any module.
	plain, err := cnat64s.NewModuleConfig(agent, "t2")
	require.NoError(t, err)
	t.Cleanup(func() { _ = plain.Free() })
	require.NoError(t, plain.Publish(agent))
}

// Test_Backend_Update_SecondControlPlaneLosesTheMapAtItsPublication
// verifies that a backend publishes through the module's own publication:
// two control planes reserve a map before either publishes, the first
// publishes, and the second is refused at the publication itself, naming
// the holder, since its reservation saw nothing published.
func Test_Backend_Update_SecondControlPlaneLosesTheMapAtItsPublication(t *testing.T) {
	harness, agent := newTestAgent(t)
	createSessionMap(t, harness, agent, "sessions")

	// The later control plane reserves the map first.
	later := nat64s.NewMapRegistry(agent)
	require.NoError(t, later.Acquire("t1", "sessions"))

	// The earlier one publishes in between.
	earlier := nat64s.NewBackend(agent, nat64s.NewMapRegistry(agent))
	_, err := earlier.Update("t0", linkingConfig("sessions"))
	require.NoError(t, err)

	// The later one's publication is the one that gives: the reservation
	// it holds from before lets it past its own check.
	_, err = nat64s.NewBackend(agent, later).Update("t1", linkingConfig("sessions"))
	require.ErrorIs(t, err, cerrors.FailedPrecondition)
	require.ErrorContains(t, err, "session map 'sessions' is linked by module 'nat64s:t0'")
	later.Release("t1", "sessions")

	// The config goes through once it links a map nobody holds.
	_, err = nat64s.NewBackend(agent, later).Update("t1", linkingConfig(""))
	require.NoError(t, err)
	require.Empty(t, later.MapOf("t1"))
}

// Test_Backend_Update_ReleasesMapMovedByAnotherControlPlane verifies that
// once another control plane moves or deletes a published config, an
// earlier control plane that originally published it no longer blocks
// another config from taking the unlinked map, and rejects its old config
// if a third config has since claimed the map.
func Test_Backend_Update_ReleasesMapMovedByAnotherControlPlane(t *testing.T) {
	harness, agent := newTestAgent(t)
	createSessionMap(t, harness, agent, "first")
	createSessionMap(t, harness, agent, "second")

	earlierRegistry := nat64s.NewMapRegistry(agent)
	earlier := nat64s.NewBackend(agent, earlierRegistry)
	later := nat64s.NewBackend(agent, nat64s.NewMapRegistry(agent))

	// The earlier control plane publishes t0 on first.
	_, err := earlier.Update("t0", linkingConfig("first"))
	require.NoError(t, err)
	require.Empty(t, earlierRegistry.MapOf("t0"))

	// The newer control plane moves t0 from first to second.
	_, err = later.Update("t0", linkingConfig("second"))
	require.NoError(t, err)

	// The earlier control plane must consult the published generation and
	// allow t1 to acquire the now-unlinked first map.
	_, err = earlier.Update("t1", linkingConfig("first"))
	require.NoError(t, err, "a map unlinked by another control plane must be free")

	// The newer control plane deletes t1; the earlier control plane must
	// allow t2 to take first without restarting.
	require.NoError(t, later.Delete("t1"))
	_, err = earlier.Update("t2", linkingConfig("first"))
	require.NoError(t, err, "a map freed by a delete in another control plane must be free")

	// With t2 now linking first, the earlier control plane must refuse to
	// re-publish t0 on first, naming the published holder.
	_, err = earlier.Update("t0", linkingConfig("first"))
	require.ErrorIs(t, err, nat64s.ErrMapReserved)
	require.ErrorContains(t, err, `"first" is linked by config "t2"`)
}
