//go:build linux && (amd64 || arm64)

package routeshm_test

import (
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routeshm"
)

// newModule returns the route module "route0" the owner built over the
// devices, with its device table, freed when the test ends.
func newModule(t *testing.T, owner *agent.Agent, devices ...string) (*layout.RouteModuleConfig, []string) {
	t.Helper()
	module, table, err := routeshm.NewModule(owner, "route0", devices)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, routeshm.FreeModule(module)) })
	return routeModuleOf(module), table
}

// Test_NewModule_RefusesBeforeAllocating verifies that a module or device
// name its field cannot hold whole is refused as an invalid name before
// anything is allocated.
//
// The owner has no agent, so any allocation from it would fault.
func Test_NewModule_RefusesBeforeAllocating(t *testing.T) {
	cases := []struct {
		name    string
		module  string
		devices []string
	}{
		{name: "module name without room for its terminator", module: strings.Repeat("r", len(layout.CpModule{}.Name))},
		{name: "module name with a NUL byte", module: "route\x000"},
		{
			name:    "device name without room for its terminator",
			module:  "route0",
			devices: []string{"port0", strings.Repeat("d", len(layout.CpModuleDevice{}.Name))},
		},
		{name: "device name with a NUL byte", module: "route0", devices: []string{"port\x000"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := routeshm.NewModule(&agent.Agent{}, tc.module, tc.devices)

			require.ErrorIs(t, err, cpconfig.ErrInvalidName)
		})
	}
}

// Test_NewModule_RegistersCountersInOrder verifies that the module counts
// in the route counters, registered after the counters every module has,
// in C's order, each of packets and bytes, under the ids its fields hold.
func Test_NewModule_RegistersCountersInOrder(t *testing.T) {
	config, _ := newModule(t, newOwner(4*datasize.MB))
	ids := []uint64{
		config.CountersV4.Forwarded,
		config.CountersV6.Forwarded,
		config.CountersV4.DropNoRoute,
		config.CountersV6.DropNoRoute,
		config.CountersV4.DropTtlExpired,
		config.CountersV6.DropTtlExpired,
		config.DropNonIpCounterId,
		config.CountersV4.DropEmptyRouteList,
		config.CountersV6.DropEmptyRouteList,
		config.CountersV4.DropDeviceUnresolved,
		config.CountersV6.DropDeviceUnresolved,
	}
	registry := &config.CpModule.CounterRegistry
	counters := sliceOf(registry.Names.Get(), registry.Count)
	first := registry.Count - uint64(len(routeshm.ModuleCounters))

	for idx, name := range routeshm.ModuleCounters {
		require.Equal(t, first+uint64(idx), ids[idx], "the id of %q", name)
		require.Equal(t, name, shm.String(counters[ids[idx]].Name[:]))
		require.EqualValues(t, 2, counters[ids[idx]].Size, "the values of %q", name)
	}
}

// Test_NewModule_LinksTableAndDevices verifies that the module links the
// route table of its own name first and the devices in order, and returns
// its device table by index.
//
// The table opens with the any-device entry; an empty name is skipped and
// a name named again keeps its index, so a table read back from a
// published module grows only by the devices it lacks.
func Test_NewModule_LinksTableAndDevices(t *testing.T) {
	cases := []struct {
		name    string
		devices []string
		want    []string
	}{
		{name: "no devices", want: []string{""}},
		{name: "devices in order", devices: []string{"port1", "port0"}, want: []string{"", "port1", "port0"}},
		{name: "a device named again", devices: []string{"port0", "port1", "port0"}, want: []string{"", "port0", "port1"}},
		{
			name:    "a published table grown by a device",
			devices: []string{"", "port0", "port1", "port2"},
			want:    []string{"", "port0", "port1", "port2"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config, table := newModule(t, newOwner(4*datasize.MB), tc.devices...)

			require.Equal(t, tc.want, table)
			links := sliceOf(config.CpModule.Objects.Get(), config.CpModule.ObjectCount)
			require.Len(t, links, 1)
			require.Zero(t, config.FibLinkIdx)
			require.Equal(t, "route_fib", shm.String(links[0].Type[:]))
			require.Equal(t, "route0", shm.String(links[0].Name[:]))
		})
	}
}

// Test_NewModule_ExhaustionFreesEverything verifies that a module build
// failing at any of its allocations, the header's, the table link's, the
// counters' or a device link's, fails as exhausted and leaves no trace.
func Test_NewModule_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner(4 * datasize.MB)

	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		module, _, err := routeshm.NewModule(owner, "route0", []string{"port0", "port1", "port2"})
		if err == nil {
			err = routeshm.FreeModule(module)
		}
		require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
		require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
		return err
	})
}

// Test_FreeModule_ReturnsEveryByte verifies that a module's free gives
// its agent back every byte its build took, its memory context unlinked
// and the free's hold returned.
func Test_FreeModule_ReturnsEveryByte(t *testing.T) {
	owner := newOwner(4 * datasize.MB)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, _, err := routeshm.NewModule(owner, "route0", []string{"port0", "port1"})
	require.NoError(t, err)

	require.NoError(t, routeshm.FreeModule(module))

	requireAgentAsFound(t, owner, free)
}

// Test_FreeModule_RefusedWhilePublishedThenFreed verifies that a
// published module is refused as still referenced until it is deleted,
// and then frees, giving its agent back every byte.
func Test_FreeModule_RefusedWhilePublishedThenFreed(t *testing.T) {
	dataplane := newRouteDataplane(t)
	instance := dataplane.Instance()
	free := shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator)
	module, object := dataplane.publish(t, "route0", []string{"port1"})

	require.ErrorIs(t, routeshm.FreeModule(module), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteModule(instance, "route", "route0", dataplane.deliver()))
	require.NoError(t, routeshm.FreeModule(module))
	require.NoError(t, cpconfig.DeleteObject(instance, "route_fib", "route0", dataplane.deliver()))
	require.NoError(t, routeshm.FreeFIB(object))
	require.Equal(t, free, shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator), "the agent's free bytes")
}
