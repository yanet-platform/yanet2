package cnat64s_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/modules/nat64s/bindings/go/cnat64s"
	nat64spb "github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64spb/v1"
)

// sessionMapType is the object type of a NAT64 session map.
const sessionMapType = "nat64state_map"

// Test_TimeoutMax_MatchesTheRequestBound verifies that the request
// boundary refuses exactly the timeouts the session state cannot hold.
func Test_TimeoutMax_MatchesTheRequestBound(t *testing.T) {
	require.Equal(t, uint32(nat64spb.MaxTimeout), uint32(cnat64s.TimeoutMax))
}

// Test_PortHiMax_MatchesTheRequestBound verifies that the request boundary
// refuses exactly the port windows the dataplane cannot hold.
func Test_PortHiMax_MatchesTheRequestBound(t *testing.T) {
	require.Equal(t, uint32(nat64spb.PortRangeHiMax), uint32(cnat64s.PortHiMax))
}

// Test_MTUv6Max_MatchesTheRequestBound verifies that the request boundary
// refuses exactly the IPv6 MTU limits the translation cannot carry.
func Test_MTUv6Max_MatchesTheRequestBound(t *testing.T) {
	require.Equal(t, uint32(nat64spb.MaxIPv6MTU), uint32(cnat64s.MTUv6Max))
}

// Test_TimeoutMinima_MatchTheStateConstants verifies that the minima the
// request boundary enforces are the ones the session state states.
func Test_TimeoutMinima_MatchTheStateConstants(t *testing.T) {
	require.Equal(t, uint32(nat64spb.MinUDPTimeout), uint32(cnat64s.UDPTimeoutMin))
	require.Equal(t, uint32(nat64spb.MinTCPTransitoryTimeout), uint32(cnat64s.TCPTransitoryTimeoutMin))
	require.Equal(t, uint32(nat64spb.MinTCPEstablishedTimeout), uint32(cnat64s.TCPEstablishedTimeoutMin))
}

// Test_ModuleConfig_Update_CarriesEveryTimeout verifies that each timeout
// knob reaches the config under its own name, through the binding.
func Test_ModuleConfig_Update_CarriesEveryTimeout(t *testing.T) {
	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(64 * datasize.MB),
		DPMemory:      uint64(4 * datasize.MB),
		WorkerCount:   1,
		Modules:       []string{"nat64s"},
		ObjectsToLoad: []string{sessionMapType},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	agent, err := harness.SharedMemory().AgentAttach(
		"nat64s-knobs-test",
		0,
		4*datasize.MB,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	module, err := cnat64s.NewModuleConfig(agent, "knobs")
	require.NoError(t, err)
	t.Cleanup(func() { _ = module.Free() })

	// Distinct on every knob, so two of them swapped cannot read right.
	want := cnat64s.SessionTimeout{
		UDP:            301,
		ICMP:           61,
		TCPTransitory:  241,
		TCPEstablished: 7201,
	}
	require.NoError(t, module.Update(cnat64s.ModuleUpdate{Timeout: want}))
	got, err := module.Timeouts()
	require.NoError(t, err)
	require.Equal(t, want, got)

	// A config left unset holds every knob unset.
	fresh, err := cnat64s.NewModuleConfig(agent, "unset")
	require.NoError(t, err)
	t.Cleanup(func() { _ = fresh.Free() })
	got, err = fresh.Timeouts()
	require.NoError(t, err)
	require.Equal(t, cnat64s.SessionTimeout{}, got)

	require.NoError(t, fresh.Free())
	_, err = fresh.Timeouts()
	require.Error(t, err, "a freed config holds nothing to read")
}

// newReadTestAgent provides an agent on a dataplane that has the nat64s
// module and the nat64 map object type loaded.
func newReadTestAgent(t *testing.T) *ffi.Agent {
	t.Helper()

	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(64 * datasize.MB),
		DPMemory:      uint64(4 * datasize.MB),
		WorkerCount:   1,
		Modules:       []string{"nat64s"},
		ObjectsToLoad: []string{sessionMapType},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	agent, err := harness.SharedMemory().AgentAttach("nat64s-read-test", 0, 4*datasize.MB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })
	return agent
}

// publishConfigWithoutAMap publishes a nat64s config that links no map
// under the given name.
func publishConfigWithoutAMap(t *testing.T, agent *ffi.Agent, name string) {
	t.Helper()

	module, err := cnat64s.NewModuleConfig(agent, name)
	require.NoError(t, err)
	require.NoError(t, module.Update(cnat64s.ModuleUpdate{}))
	require.NoError(t, agent.UpdateModules([]ffi.ModuleConfig{module.AsFFIModule()}))
}

// Test_ReadSessions_UnpublishedConfigIsNotFound verifies that a config
// that is not published fails the read as not found, apart from the
// refusal of a config that links no map.
func Test_ReadSessions_UnpublishedConfigIsNotFound(t *testing.T) {
	agent := newReadTestAgent(t)
	unpublished, err := cnat64s.NewModuleConfig(agent, "unpublished")
	require.NoError(t, err)
	t.Cleanup(func() { _ = unpublished.Free() })

	_, _, err = cnat64s.ReadSessions(agent, "unpublished", cnat64s.SessionCursor{}, 0, 1)
	require.ErrorIs(t, err, ffi.ErrNotFound)
	require.NotErrorIs(t, err, cnat64s.ErrNoSessionMap)
}

// Test_ReadSessions_ConfigWithoutAMapIsErrNoSessionMap verifies that a
// published config that links no map is refused as ErrNoSessionMap.
func Test_ReadSessions_ConfigWithoutAMapIsErrNoSessionMap(t *testing.T) {
	agent := newReadTestAgent(t)
	publishConfigWithoutAMap(t, agent, "linkless")

	_, _, err := cnat64s.ReadSessions(agent, "linkless", cnat64s.SessionCursor{}, 0, 1)
	require.ErrorIs(t, err, cnat64s.ErrNoSessionMap)
}

// Test_ReadSessions_ZeroCountReadsNothing verifies that a page asked for
// nothing reads nothing and leaves the cursor as it came, whatever the
// config.
func Test_ReadSessions_ZeroCountReadsNothing(t *testing.T) {
	agent := newReadTestAgent(t)
	unpublished, err := cnat64s.NewModuleConfig(agent, "unpublished")
	require.NoError(t, err)
	t.Cleanup(func() { _ = unpublished.Free() })

	sessions, cursor, err := cnat64s.ReadSessions(
		agent, "unpublished", cnat64s.SessionCursor{Pos: 7}, 0, 0,
	)
	require.NoError(t, err)
	require.Empty(t, sessions)
	require.Equal(t, cnat64s.SessionCursor{Pos: 7}, cursor)
}
