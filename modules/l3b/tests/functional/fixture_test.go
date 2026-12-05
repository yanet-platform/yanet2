package l3b_test

import (
	"fmt"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// testAgent is the attachment the pipeline is wired through, paired with the
// native view the L3B configurations are built and published through.
type testAgent struct {
	*ffi.Agent
	Native   *agent.Agent
	Delivery cpconfig.UpdateOption
}

// attachTestAgent attaches an agent of the given arena size to the harness.
func attachTestAgent(t *testing.T, harness *dataplaneut.Harness, name string, memory datasize.ByteSize) *testAgent {
	t.Helper()
	attached, err := harness.SharedMemory().AgentAttach(name, 0, memory)
	require.NoError(t, err)
	t.Cleanup(func() { _ = attached.CleanUp() })
	return &testAgent{
		Agent:    attached,
		Native:   harness.NativeAgent(t, attached),
		Delivery: cpconfig.WithDelivery(harness.NativeDelivery(t)),
	}
}

// UpdateModules publishes natively built module configurations.
func (m *testAgent) UpdateModules(modules []*layout.CpModule) error {
	return cpconfig.UpdateModules(m.Native.Instance, modules, m.Delivery)
}

// DeleteObject takes an object of the given type out of the configuration.
func (m *testAgent) DeleteObject(objectType, name string) error {
	return cpconfig.DeleteObject(m.Native.Instance, objectType, name, m.Delivery)
}

// BlockAllocatorFreeSize reports the free bytes of the agent's arena.
func (m *testAgent) BlockAllocatorFreeSize() uintptr {
	return shmalloc.FreeSize(&m.Native.Agent.BlockAllocator)
}

// testModule owns an L3B module configuration until no generation holds it.
type testModule struct {
	Owner  *testAgent
	Name   string
	Config *layout.CpModule
}

// newTestModule builds an L3B module configuration without rules.
func newTestModule(owner *testAgent, name string) (*testModule, error) {
	module, err := moduleshm.NewConfig(owner.Native, name, nil)
	if err != nil {
		return nil, err
	}
	return &testModule{Owner: owner, Name: name, Config: module}, nil
}

// Module returns the shared-memory handle to publish.
func (m *testModule) Module() *layout.CpModule { return m.Config }

// Update installs the destination filter rules, linking the virtual service
// object each rule names; the services must already be published.
func (m *testModule) Update(rules []moduleshm.DestinationFilterRule) error {
	module, err := moduleshm.NewConfig(m.Owner.Native, m.Name, rules)
	if err != nil {
		return err
	}
	if err := m.Free(); err != nil {
		_ = moduleshm.Free(module)
		return err
	}
	m.Config = module
	return nil
}

// Free releases the module once no generation references it; it is a no-op
// after a successful release.
func (m *testModule) Free() error {
	if m.Config == nil {
		return nil
	}
	if err := moduleshm.Free(m.Config); err != nil {
		return err
	}
	m.Config = nil
	return nil
}

// testService is a native service handle carrying the table its publish needs.
type testService struct {
	*objectshm.VirtualService
	owner *testAgent
	table *objectshm.SessionTable
}

// createSessionTable builds an unpublished table owned by the agent. A zero
// index size selects the default.
func createSessionTable(owner *testAgent, name string, workers uint16, size uint32) (*objectshm.SessionTable, error) {
	return objectshm.NewSessionTable(owner.Native, name, workers, size, 0)
}

// createVirtualService builds an unpublished service over a caller-owned
// table; the service only points at the table, it does not own it.
func createVirtualService(owner *testAgent, name string, config objectshm.VirtualServiceConfig, table *objectshm.SessionTable) (*testService, error) {
	service, err := objectshm.NewVirtualService(owner.Native, name, config, table)
	if err != nil {
		return nil, err
	}
	return &testService{VirtualService: service, owner: owner, table: table}, nil
}

// Publish upserts the service with the table it points at, and blocks until
// every worker has advanced to the generation. Re-publishing a replacement
// under the same name swaps the service atomically.
func (m *testService) Publish() error {
	return cpconfig.UpdateObjects(
		m.owner.Native.Instance,
		[]*layout.CpObject{m.Object(), m.table.Object()},
		m.owner.Delivery,
	)
}

// ReadSessions pages through the session records of the service's table.
//
// The token returned with a page continues its listing, the page size given
// bounds the result, and the token is 0 once the listing is complete.
func (m *testService) ReadSessions(cursor uint64, limit uint32) ([]objectshm.Session, uint64, uint64, error) {
	return m.VirtualService.ReadSessions(m.owner.Native.Instance, cursor, limit)
}

// realInfo is one real-server record as read from a built service.
type realInfo struct {
	Family             objectshm.IPFamily
	Enabled            bool
	DestinationAddress netip.Addr
	SourceNet          xnetip.Network
}

// serviceInfo is the scheduling masks and the real servers of a built service.
type serviceInfo struct {
	HashMask    uint32
	RealServers []realInfo
}

// Inspect reads the scheduler masks and the real server records of the
// service allocation; weights are control-plane state and not part of it.
func (m *testService) Inspect() (serviceInfo, error) {
	value := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(m.Object())).VirtualService
	info := serviceInfo{HashMask: value.SchedulerHashMask}
	for _, real := range unsafe.Slice(value.RealServers.Get(), value.RealServerCount) {
		item := realInfo{
			Family:  objectshm.IPFamily(real.Type),
			Enabled: real.State == layout.RealState(layout.L3bRealEnabled),
		}
		if real.Type == layout.IpFamily(layout.L3bIp4) {
			network := (*layout.Net4)(unsafe.Pointer(&real.SourceNet))
			parsed, err := xnetip.Network4From(netip.AddrFrom4(network.Addr), netip.AddrFrom4(network.Mask))
			if err != nil {
				return serviceInfo{}, err
			}
			item.SourceNet = xnetip.NetworkFrom4(parsed)
			item.DestinationAddress = netip.AddrFrom4((*layout.Net4Addr)(unsafe.Pointer(&real.DestinationAddr)).Bytes)
		} else {
			network := (*layout.Net6)(unsafe.Pointer(&real.SourceNet))
			parsed, err := xnetip.Network6From(netip.AddrFrom16(network.Addr), netip.AddrFrom16(network.Mask))
			if err != nil {
				return serviceInfo{}, err
			}
			item.SourceNet = xnetip.NetworkFrom6(parsed)
			item.DestinationAddress = netip.AddrFrom16((*layout.Net6Addr)(unsafe.Pointer(&real.DestinationAddr)).Bytes)
		}
		info.RealServers = append(info.RealServers, item)
	}
	return info, nil
}

// objectCounters selects the counters of a published object itself.
func objectCounters(service string) []zone.CounterTag {
	return []zone.CounterTag{{Key: "object_name", Value: service}, {Key: "kind", Value: "object"}}
}

// linkCounter selects the counter a module link holds for a service.
func linkCounter(service, module string) []zone.CounterTag {
	return []zone.CounterTag{
		{Key: "object_name", Value: service},
		{Key: "kind", Value: "module_object_link"},
		{Key: "module_name", Value: module},
	}
}

// readCounter sums the values of a named counter over the workers, in the
// storages of the published generation the tags select.
func readCounter(instance *zone.Instance, tags []zone.CounterTag, name string) ([]uint64, error) {
	generation, err := instance.Pin()
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	groups, err := generation.Counters(tags)
	if err != nil {
		return nil, err
	}
	for _, group := range groups {
		for _, counter := range group.Counters {
			if counter.Name != name {
				continue
			}
			var sum []uint64
			for _, values := range counter.Values {
				for idx, value := range values {
					if idx == len(sum) {
						sum = append(sum, 0)
					}
					sum[idx] += value
				}
			}
			return sum, nil
		}
	}
	return nil, fmt.Errorf("counter %q not found in the selected storages", name)
}

// counterNames returns, sorted, the counters the tags select.
func counterNames(instance *zone.Instance, tags []zone.CounterTag) ([]string, error) {
	generation, err := instance.Pin()
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	groups, err := generation.Counters(tags)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, group := range groups {
		for _, counter := range group.Counters {
			names = append(names, counter.Name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// readServiceCounter reads the packets and bytes of a named counter of a
// published service.
func readServiceCounter(instance *zone.Instance, service, name string) (uint64, uint64, error) {
	values, err := readCounter(instance, objectCounters(service), name)
	if err != nil {
		return 0, 0, err
	}
	if len(values) < 2 {
		return 0, 0, fmt.Errorf("counter %q of virtual service %q has %d values, two expected", name, service, len(values))
	}
	return values[0], values[1], nil
}

// serviceState identifies the published objects of a service and the
// counters of the generation publishing them.
type serviceState struct {
	Service, Table  uintptr
	TableReferences uint64
	Generation      uint64
	Counters        []zone.CounterGroup
}

// readServiceState snapshots what a rejected replacement must leave intact:
// the published objects, the table's configuration references, the
// generation and every counter it shows.
func readServiceState(t *testing.T, owner *testAgent, service string) serviceState {
	t.Helper()
	generation, err := owner.Native.Instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	var state serviceState
	if generation.Gen != nil {
		state.Generation = generation.Gen.Gen
	}
	if object := generation.LookupObject(objectshm.VirtualServiceObjectType, service); object != nil {
		state.Service = uintptr(unsafe.Pointer(object))
	}
	if object := generation.LookupObject(objectshm.SessionTableObjectType, service); object != nil {
		state.Table = uintptr(unsafe.Pointer(object))
		state.TableReferences = atomic.LoadUint64(&object.Entity.ConfigItem.Refcnt)
	}
	state.Counters, err = generation.Counters(nil)
	require.NoError(t, err)
	return state
}
