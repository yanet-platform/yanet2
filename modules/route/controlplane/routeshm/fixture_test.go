//go:build linux && (amd64 || arm64)

package routeshm_test

import (
	"net/netip"
	"slices"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routeshm"
)

// ownerMemory is a test agent's memory before its arena: a dataplane zone
// header whose module table names route and whose object table names the
// route table, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Modules [1]layout.DpModule
	Objects [1]layout.DpObject
	Agent   layout.Agent
}

// newOwner returns an agent over an arena of the size serving a dataplane
// that knows route and its table, all in one block of Go memory the
// relative pointers stay within.
func newOwner(size datasize.ByteSize) *agent.Agent {
	backing := make([]byte, size)
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Modules[0].Name[:], "route")
	memory.Dp.ModuleCount = uint64(len(memory.Modules))
	memory.Dp.DpModules.Set(&memory.Modules[0])
	shm.CopyString(memory.Objects[0].Name[:], "route_fib")
	memory.Dp.ObjectCount = uint64(len(memory.Objects))
	memory.Dp.DpObjects.Set(&memory.Objects[0])

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// requireAgentAsFound fails unless the agent holds the free bytes it held
// before, no memory context and no hold.
func requireAgentAsFound(t *testing.T, owner *agent.Agent, free uintptr) {
	t.Helper()
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
	require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
	require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
}

// local is the source MAC address of every nexthop of the tests.
var local = [6]byte{0x02, 0, 0, 0, 0, 0x01}

// neighbour returns the MAC address of the neighbour of that number.
func neighbour(number byte) [6]byte {
	return [6]byte{0x02, 0, 0, 0, 0, number}
}

// hop returns the nexthop to the neighbour of that number through the
// device, counted under the counter name, none for an empty one.
func hop(number byte, device, counter string) routeshm.Nexthop {
	return routeshm.Nexthop{DstMAC: neighbour(number), SrcMAC: local, Device: device, Counter: counter}
}

// prefixEntry returns the entry mapping every address of the prefix to
// the nexthops.
func prefixEntry(prefix string, nexthops ...routeshm.Nexthop) routeshm.Entry {
	network, ok := xnetip.NetworkFromPrefix(netip.MustParsePrefix(prefix))
	if !ok {
		panic("invalid prefix " + prefix)
	}
	return routeshm.Entry{Start: network.Addr(), End: network.LastAddr(), Nexthops: nexthops}
}

// fibObjectOf returns the route table object an object header opens.
func fibObjectOf(object *layout.CpObject) *layout.RouteFibObject {
	return (*layout.RouteFibObject)(unsafe.Pointer(object))
}

// routeModuleOf returns the route module a module header opens.
func routeModuleOf(module *layout.CpModule) *layout.RouteModuleConfig {
	return (*layout.RouteModuleConfig)(unsafe.Pointer(module))
}

// tableDevices is the device table of the tables the tests build in Go
// memory: the any-device entry, then two devices.
var tableDevices = []string{"", "port0", "port1"}

// newTable returns the route table "route0" the owner built of the
// entries over the device table of the tests, freed when the test ends.
func newTable(t *testing.T, owner *agent.Agent, entries ...routeshm.Entry) *layout.RouteFibObject {
	t.Helper()
	object, err := routeshm.NewFIB(owner, "route0", tableDevices, slices.Values(entries), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, routeshm.FreeFIB(object)) })
	return fibObjectOf(object)
}

// sliceOf returns the count items of an array, none for a nil array.
func sliceOf[T any](first *T, count uint64) []T {
	if first == nil {
		return nil
	}
	return unsafe.Slice(first, count)
}

// counterNames returns the names a counter registry holds, by id.
func counterNames(registry *layout.CounterRegistry) []string {
	var names []string
	for idx := range registry.Count {
		counter := registry.Counter(idx)
		names = append(names, shm.String(counter.Name[:]))
	}
	return names
}

// routeDevices are the devices of the test dataplane, in index order.
var routeDevices = []string{"port0", "port1", "port2"}

// routeDataplane is a dataplane of the devices that loads route, its table
// object and plain devices, with the agent "owner" attached.
type routeDataplane struct {
	*nativetest.Dataplane
	owner *agent.Agent
}

// newRouteDataplane returns a one-worker dataplane with the agent "owner"
// attached and nothing published.
func newRouteDataplane(t testing.TB) *routeDataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     routeDevices,
		Modules:     []string{"route"},
		ObjectTypes: []string{"route_fib"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "owner", uint64(64*datasize.MB))
	require.NoError(t, err)
	return &routeDataplane{Dataplane: dataplane, owner: owner}
}

// deliver returns the option that hands a publication to the dataplane's
// worker.
func (m *routeDataplane) deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// publish builds and publishes the table of the entries over the module's
// device table and, when the name has no published module yet, the
// module linking the devices, the table first, as the service publishes
// a first config. It returns them with the facts of the table.
func (m *routeDataplane) publish(t *testing.T, name string, devices []string, entries ...routeshm.Entry) (*layout.CpModule, *layout.CpObject, routeshm.TableFacts) {
	t.Helper()
	instance := m.Instance()
	module, table, err := routeshm.NewModule(m.owner, name, devices)
	require.NoError(t, err)
	object, err := routeshm.NewFIB(m.owner, name, table, slices.Values(entries), nil)
	require.NoError(t, err)
	facts := routeshm.Seal(object)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{object}, m.deliver()))
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, m.deliver()))
	return module, object, facts
}
