//go:build linux && (amd64 || arm64)

package fwstateshm_test

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
)

// ownerMemory is a test agent's memory before its arena: a dataplane zone
// header whose module table names fwstate, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Modules [2]layout.DpModule
	Agent   layout.Agent
}

// newOwner returns an agent over a 4 MiB arena serving a dataplane of
// that many workers that knows fwstate, all in one block of Go memory.
func newOwner(workers uint64) *agent.Agent {
	backing := make([]byte, 4<<20)
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Modules[0].Name[:], "fwstate")
	shm.CopyString(memory.Modules[1].Name[:], fwstateshm.ReceiverType)
	memory.Dp.ModuleCount = uint64(len(memory.Modules))
	memory.Dp.DpModules.Set(&memory.Modules[0])
	memory.Dp.WorkerCount = workers
	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// configOf returns the fwstate configuration a module header opens.
func configOf(module *layout.CpModule) *layout.FwstateModuleConfig {
	return (*layout.FwstateModuleConfig)(unsafe.Pointer(module))
}

// newModule returns the configuration fw0 the owner built, freed when the
// test ends.
func newModule(t *testing.T, owner *agent.Agent, sync *fwstateshm.SyncConfig, mapV4, mapV6 string) *layout.FwstateModuleConfig {
	t.Helper()
	build := fwstateshm.NewModule
	if sync != nil && len(sync.Listeners) > 0 {
		build = fwstateshm.NewReceiver
	}
	module, err := build(owner, "fw0", sync, mapV4, mapV6)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fwstateshm.FreeModule(module)) })
	return configOf(module)
}

// syncOf returns sync settings of distinct timeouts with that many
// endpoints, ports counting up from 9000.
func syncOf(count int) *fwstateshm.SyncConfig {
	sync := &fwstateshm.SyncConfig{
		TcpSynAck: 1, TcpSyn: 2, TcpFin: 3, Tcp: 4, Udp: 5, Default: 6,
		SyncSuppressTimeout: 7, SyncMTU: 1280,
	}
	for idx := range count {
		sync.Endpoints = append(sync.Endpoints, fwstateshm.SyncEndpoint{
			SrcAddr: netip.MustParseAddr(fmt.Sprintf("fd00::%x", idx+1)).As16(),
			DstAddr: netip.MustParseAddr(fmt.Sprintf("2001:db8::%x", idx+1)).As16(),
			Port:    uint16(9000 + idx),
		})
	}
	return sync
}

// listenersOf builds a receiver policy with distinct listener ports.
func listenersOf(count int) *fwstateshm.SyncConfig {
	sync := syncOf(0)
	for idx := range count {
		sync.Listeners = append(sync.Listeners, fwstateshm.SyncListenEndpoint{
			DstAddr: netip.MustParseAddr(fmt.Sprintf("ff02::%x", idx+1)).As16(),
			Port:    uint16(9100 + idx),
		})
	}
	return sync
}

// Test_NewModule_WritesSettings verifies that a configuration holds the
// default settings without given ones, and otherwise the given timeouts,
// suppression window and MTU, with each endpoint or listener port in
// network byte order.
func Test_NewModule_WritesSettings(t *testing.T) {
	cases := []struct {
		name string
		sync *fwstateshm.SyncConfig
	}{
		{name: "no settings"},
		{name: "no endpoints", sync: syncOf(0)},
		{name: "one endpoint", sync: syncOf(1)},
		{name: "64 listeners", sync: listenersOf(64)},
		{name: "64 endpoints", sync: syncOf(64)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := newModule(t, newOwner(2), tc.sync, "", "")

			want := fwstateshm.DefaultSyncConfig()
			if tc.sync != nil {
				want = *tc.sync
			}
			settings := &config.SyncConfig
			require.Equal(t, layout.FwstateTimeouts{
				TcpSynAck: want.TcpSynAck, TcpSyn: want.TcpSyn, TcpFin: want.TcpFin,
				Tcp: want.Tcp, Udp: want.Udp, Default: want.Default,
			}, settings.Timeouts)
			require.Equal(t, want.SyncSuppressTimeout, settings.SyncSuppressTimeout)
			require.Equal(t, want.SyncMTU, settings.SyncMtu)
			require.Equal(t, uint32(len(want.Endpoints)), settings.EndpointCount)
			require.Equal(t, uint32(len(want.Listeners)), settings.ListenerCount)
			require.Equal(t, len(want.Endpoints) == 0, settings.Endpoints.IsNil())
			require.Equal(t, len(want.Listeners) == 0, settings.Listeners.IsNil())
			endpoints := unsafe.Slice(settings.Endpoints.Get(), settings.EndpointCount)
			for idx, endpoint := range want.Endpoints {
				require.Equal(t, endpoint.SrcAddr, endpoints[idx].SrcAddr)
				require.Equal(t, endpoint.DstAddr, endpoints[idx].DstAddr)
				port := (*[2]byte)(unsafe.Pointer(&endpoints[idx].Port))
				require.Equal(t, [2]byte{byte(endpoint.Port >> 8), byte(endpoint.Port)}, *port, "endpoint %d's port", idx)
			}
			listeners := unsafe.Slice(settings.Listeners.Get(), settings.ListenerCount)
			for idx, listener := range want.Listeners {
				require.Equal(t, listener.DstAddr, listeners[idx].DstAddr)
				port := (*[2]byte)(unsafe.Pointer(&listeners[idx].Port))
				require.Equal(t, [2]byte{byte(listener.Port >> 8), byte(listener.Port)}, *port, "listener %d's port", idx)
			}
		})
	}
}

// Test_DefaultSyncConfig_MatchesRequestDefaults verifies that the
// settings a configuration starts from are those requests merge over, the
// production timeouts and MTU of the dataplane's headers and the UDP and
// other timeouts only these defaults now hold.
func Test_DefaultSyncConfig_MatchesRequestDefaults(t *testing.T) {
	defaults := fwstateshm.DefaultSyncConfig()
	request := fwstatefb.DefaultSyncConfig()

	require.Equal(t, fwstateshm.SyncConfig{
		TcpSynAck: *request.TcpSynAck, TcpSyn: *request.TcpSyn, TcpFin: *request.TcpFin,
		Tcp: *request.Tcp, Udp: *request.Udp, Default: *request.Default,
		SyncSuppressTimeout: *request.SyncSuppressTimeout, SyncMTU: uint16(*request.SyncMtu),
	}, defaults)
	require.Equal(t, uint64(layout.FwStateDefaultTimeout), defaults.Tcp)
	require.Equal(t, uint16(layout.FwstateSyncDefaultMtu), defaults.SyncMTU)
	require.Equal(t, uint64(30e9), defaults.Udp)
	require.Equal(t, uint64(16e9), defaults.Default)
}

// Test_RequestLimits_MatchDataplane verifies that the bounds requests are
// validated against are the dataplane's: the largest TTL a state stores
// and the smallest sync MTU.
func Test_RequestLimits_MatchDataplane(t *testing.T) {
	require.Equal(t, fwstatefb.TTL48Max, fwstateshm.TTL48Max)
	require.Equal(t, fwstatefb.MinSyncMTU, uint32(fwstateshm.MinSyncMTU))
}

// Test_NewModule_LinksNamedMaps verifies that a configuration marks the
// links of families without a map absent and links the named maps, the
// IPv4 one first.
func Test_NewModule_LinksNamedMaps(t *testing.T) {
	none := layout.FwstateObjectLinkNone
	cases := []struct {
		name         string
		mapV4, mapV6 string
		links        []string
		wantV4       uint64
		wantV6       uint64
	}{
		{name: "no maps", wantV4: none, wantV6: none},
		{name: "ipv4 map only", mapV4: "fw4", links: []string{"fwstate_map_v4:fw4"}, wantV4: 0, wantV6: none},
		{name: "ipv6 map only", mapV6: "fw6", links: []string{"fwstate_map_v6:fw6"}, wantV4: none, wantV6: 0},
		{name: "both maps", mapV4: "fw4", mapV6: "fw6", links: []string{"fwstate_map_v4:fw4", "fwstate_map_v6:fw6"}, wantV4: 0, wantV6: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := newModule(t, newOwner(1), nil, tc.mapV4, tc.mapV6)

			var links []string
			for _, link := range unsafe.Slice(config.CpModule.Objects.Get(), config.CpModule.ObjectCount) {
				links = append(links, shm.String(link.Type[:])+":"+shm.String(link.Name[:]))
			}
			require.Equal(t, tc.links, links)
			require.Equal(t, tc.wantV4, config.V4ObjectLinkIdx)
			require.Equal(t, tc.wantV6, config.V6ObjectLinkIdx)
		})
	}
}

// Test_NewModule_RegistersCounters verifies that a configuration registers
// its counters after those every module has, in the dataplane's order and
// sizes, under the ids it records.
func Test_NewModule_RegistersCounters(t *testing.T) {
	config := newModule(t, newOwner(1), nil, "", "")
	registry := &config.CpModule.CounterRegistry
	want := []struct {
		Name string
		Size uint64
		ID   uint64
	}{
		{"fwstate_sync", 2, config.SyncPacketsCounterId},
		{"fwstate_passthrough", 2, config.PassthroughCounterId},
		{"fwstate_sync_v4_inserted", 1, config.SyncV4InsertedCounterId},
		{"fwstate_sync_v6_inserted", 1, config.SyncV6InsertedCounterId},
		{"fwstate_sync_v4_insert_failed", 1, config.SyncV4InsertFailedCounterId},
		{"fwstate_sync_v6_insert_failed", 1, config.SyncV6InsertFailedCounterId},
		{"fwstate_sync_v4_suppressed", 1, config.SyncV4SuppressedCounterId},
		{"fwstate_sync_v6_suppressed", 1, config.SyncV6SuppressedCounterId},
		{"fwstate_external_dropped", 2, config.ExternalDroppedCounterId},
		{"fwstate_internal_forwarded", 2, config.InternalForwardedCounterId},
		{"fwstate_sync_alloc_failed", 1, config.SyncAllocFailedCounterId},
	}
	first := registry.Count - uint64(len(want))
	for idx, counter := range want {
		require.Equal(t, first+uint64(idx), counter.ID, "%s registers in order", counter.Name)
		require.Equal(t, counter.Name, shm.String(registry.Counter(counter.ID).Name[:]))
		require.Equal(t, counter.Size, registry.Counter(counter.ID).Size, "%s's size", counter.Name)
	}
}

// Test_NewModule_AllocatesReadPositions verifies that a configuration
// takes one zeroed, cache-line aligned read position per dataplane worker,
// and none without workers.
func Test_NewModule_AllocatesReadPositions(t *testing.T) {
	for _, workers := range []uint64{0, 1, 4} {
		t.Run(fmt.Sprintf("%d workers", workers), func(t *testing.T) {
			config := newModule(t, newOwner(workers), nil, "", "")

			require.Equal(t, workers, config.WorkerCount)
			require.Equal(t, workers == 0, config.Positions.IsNil())
			if workers == 0 {
				return
			}
			require.Zero(t, uintptr(unsafe.Pointer(config.Positions.Get()))%64)
			require.Equal(t, make([]layout.FwstateStashPosition, workers), unsafe.Slice(config.Positions.Get(), workers))
		})
	}
}

// Test_NewModule_RefusesBeforeAllocating verifies that a bad module or map
// name and a zero endpoint or listener port are refused before anything
// is allocated.
func Test_NewModule_RefusesBeforeAllocating(t *testing.T) {
	zeroEndpoint := syncOf(2)
	zeroEndpoint.Endpoints[1].Port = 0
	zeroListener := listenersOf(2)
	zeroListener.Listeners[0].Port = 0
	cases := []struct {
		name         string
		module       string
		sync         *fwstateshm.SyncConfig
		mapV4, mapV6 string
		want         error
	}{
		{name: "module name too long", module: strings.Repeat("f", 80), want: cpconfig.ErrInvalidName},
		{name: "ipv4 map name too long", module: "fw0", mapV4: strings.Repeat("m", 80), want: cpconfig.ErrInvalidName},
		{name: "ipv6 map name with a NUL", module: "fw0", mapV6: "m\x00", want: cpconfig.ErrInvalidName},
		{name: "zero endpoint port", module: "fw0", sync: zeroEndpoint, want: fwstateshm.ErrInvalidConfig},
		{name: "zero listener port", module: "fw0", sync: zeroListener, want: fwstateshm.ErrInvalidConfig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner(2)

			build := fwstateshm.NewModule
			if tc.sync != nil && len(tc.sync.Listeners) > 0 {
				build = fwstateshm.NewReceiver
			}
			module, err := build(owner, tc.module, tc.sync, tc.mapV4, tc.mapV6)

			require.ErrorIs(t, err, tc.want)
			require.Nil(t, module)
			require.Zero(t, owner.Agent.MemoryContext.BallocCount)
		})
	}
}

// Test_NewModule_FailsEachAllocation verifies that a build refused each of
// its allocations in turn fails as exhausted and gives the agent back
// every byte, its memory contexts unlinked.
func Test_NewModule_FailsEachAllocation(t *testing.T) {
	owner := newOwner(2)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	failed := nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		module, err := fwstateshm.NewModule(owner, "fw0", syncOf(3), "fw4", "fw6")
		if err != nil {
			return err
		}
		return fwstateshm.FreeModule(module)
	})

	require.Positive(t, failed)
	requireAgentAsFound(t, owner, free)
}

// Test_FreeModule_GivesAgentBackEveryByte verifies that the free of a
// configuration with endpoints, read positions and map links
// leaves the agent as the build found it.
func Test_FreeModule_GivesAgentBackEveryByte(t *testing.T) {
	owner := newOwner(2)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, err := fwstateshm.NewModule(owner, "cycle", syncOf(5), "fw4", "fw6")
	require.NoError(t, err)
	require.Equal(t, uint64(2), configOf(module).WorkerCount)

	require.NoError(t, fwstateshm.FreeModule(module))

	requireAgentAsFound(t, owner, free)
}

// requireAgentAsFound fails unless the agent holds the free bytes it held
// before, no memory context and no hold.
func requireAgentAsFound(t *testing.T, owner *agent.Agent, free uintptr) {
	t.Helper()
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
	require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
	require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
}

// Test_FWState_ZeroPortDestinationsRejected verifies that the module
// constructor refuses a zero port: a disabled entry is an absent entry
// under the list contract, so nothing downstream needs to skip one.
func Test_FWState_ZeroPortDestinationsRejected(t *testing.T) {
	agent := newOwner(1)

	syncConfig := syncOf(1)
	syncConfig.Endpoints = append(syncConfig.Endpoints, fwstateshm.SyncEndpoint{
		SrcAddr: syncConfig.Endpoints[0].SrcAddr,
		DstAddr: syncConfig.Endpoints[0].DstAddr,
	})
	_, err := fwstateshm.NewModule(agent, "zero-port", syncConfig, "", "")
	require.ErrorIs(t, err, fwstateshm.ErrInvalidConfig)

	syncConfig = listenersOf(1)
	syncConfig.Listeners = append(syncConfig.Listeners, fwstateshm.SyncListenEndpoint{
		DstAddr: [16]byte{0xff, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1},
	})
	_, err = fwstateshm.NewReceiver(agent, "zero-port", syncConfig, "", "")
	require.ErrorIs(t, err, fwstateshm.ErrInvalidConfig)
}

// Test_FWState_RejectsWrongRole verifies that native callers cannot
// silently install destinations the selected handler ignores.
func Test_FWState_RejectsWrongRole(t *testing.T) {
	owner := newOwner(1)
	_, err := fwstateshm.NewModule(owner, "writer", listenersOf(1), "", "")
	require.ErrorIs(t, err, fwstateshm.ErrInvalidConfig)
	_, err = fwstateshm.NewReceiver(owner, "receiver", syncOf(1), "", "")
	require.ErrorIs(t, err, fwstateshm.ErrInvalidConfig)
	require.Zero(t, owner.Agent.MemoryContext.BallocCount)
}
