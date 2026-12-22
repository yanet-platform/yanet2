package route

import (
	"fmt"
	"iter"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/hwroute"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routepb/v1"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routeshm"
)

// ModuleHandle is a handle to a route module configuration in shared
// memory, owned by the control plane until it is freed.
type ModuleHandle interface {
	// Publish upserts the module config into a new configuration
	// generation. The table object it links must already be published.
	Publish() error
	Free() error
}

// FIBHandle is a handle to a forwarding table object in shared memory,
// owned by the control plane until it is freed.
type FIBHandle interface {
	// Publish upserts the object into a new configuration generation.
	Publish() error
	// ActiveNexthopCounterNames returns the deduplicated, sorted set of
	// per-nexthop counter names reachable through the resolved FIB.
	ActiveNexthopCounterNames() []string
	// RouteCount returns the number of distinct hardware nexthops the
	// table holds, those no range reaches any more included.
	RouteCount() uint64
	// FIBRangeCountV4 returns the number of IPv4 FIB ranges, equivalent
	// to counting the IPv4 entries of a dump but far cheaper.
	FIBRangeCountV4() uint64
	// FIBRangeCountV6 returns the number of IPv6 FIB ranges, equivalent
	// to counting the IPv6 entries of a dump but far cheaper.
	FIBRangeCountV6() uint64
	// HostCountV4 returns the number of directly connected IPv4 hosts.
	HostCountV4() uint64
	// HostCountV6 returns the number of directly connected IPv6 hosts.
	HostCountV6() uint64
	Free() error
}

// Published describes what the dataplane holds for a config name: the
// module's device table by index and whether its table object is out.
type Published = routeshm.Published

// CounterView is a single dataplane counter read back from one position at
// which a route config is installed.
type CounterView struct {
	Device   string
	Pipeline string
	Function string
	Chain    string
	Name     string
	// Values holds the counter slots per worker instance, indexed as
	// [instance][slot].
	Values [][]uint64
}

// Backend abstracts shared memory write-path operations for the route
// module.
//
// A config is a module config and a table object published under the
// same name. The object names egress devices by their index in the
// module's device table, so the table only ever grows and a module is
// rebuilt only when a table needs a device it lacks.
type Backend interface {
	// Published reads what is published under the name. The error wraps
	// cpconfig.ErrNotFound when no module config is published under it.
	Published(name string) (Published, error)
	// NewModule builds a module config linking the devices, without
	// publishing it. It returns the module's device table by index,
	// which may hold entries the module links on its own.
	NewModule(name string, devices []string) (ModuleHandle, []string, error)
	// NewFIB builds a table object from the supplied FIB ranges, naming
	// devices by their index in the table, without publishing it.
	NewFIB(name string, devices []string, entries []*routepb.FIBEntry, hosts []*routepb.FIBHost) (FIBHandle, error)
	// DeleteModule removes a module config from the dataplane. The error
	// wraps cpconfig.ErrNotFound when the dataplane runs none under the
	// name.
	DeleteModule(name string) error
	// DeleteFIB removes a table object from the dataplane. The error wraps
	// cpconfig.ErrNotFound when the dataplane holds none under the name.
	DeleteFIB(name string) error
	// DumpFIB reads the published table of the named config. The error
	// wraps cpconfig.ErrNotFound when the config is not published.
	DumpFIB(name string) (routeshm.FIB, error)
	// ModuleCounters reads the named counters back from every position
	// at which the named config is installed. The error reports a
	// topology that cannot be read.
	ModuleCounters(name string, counterNames []string) ([]CounterView, error)
	// NexthopCounters reads the named per-nexthop counters, which the
	// module counts on its link to the table object, from every position
	// at which the named config is installed. The error reports a
	// topology that cannot be read.
	NexthopCounters(name string, counterNames []string) ([]CounterView, error)
}

// ErrTooManyNexthops reports a FIB that resolves to more distinct hardware
// nexthops than one route config can index.
var ErrTooManyNexthops = routeshm.ErrTooManyNexthops

// backend is the real Backend implementation backed by shared memory,
// which it builds, publishes and reads without cgo.
type backend struct {
	agent   *agent.Agent
	options []cpconfig.UpdateOption
}

// NewBackend creates a backend that operates on real shared memory
// through the agent.
//
// The update options reach every publication and delete; a dataplane
// whose workers take their contexts themselves needs none.
func NewBackend(owner *agent.Agent, options ...cpconfig.UpdateOption) *backend {
	return &backend{
		agent:   owner,
		options: options,
	}
}

func (m *backend) Published(name string) (Published, error) {
	return routeshm.ReadPublished(m.agent.Instance, name)
}

func (m *backend) DumpFIB(name string) (routeshm.FIB, error) {
	return routeshm.ReadFIB(m.agent.Instance, name)
}

func (m *backend) NewModule(name string, devices []string) (ModuleHandle, []string, error) {
	module, table, err := routeshm.NewModule(m.agent, name, devices)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create module config: %w", err)
	}
	return &moduleHandle{instance: m.agent.Instance, options: m.options, module: module}, table, nil
}

func (m *backend) NewFIB(name string, devices []string, entries []*routepb.FIBEntry, hosts []*routepb.FIBHost) (FIBHandle, error) {
	object, err := routeshm.NewFIB(m.agent, name, devices, tableEntries(entries), tableHosts(hosts))
	if err != nil {
		return nil, fmt.Errorf("failed to create fib object: %w", err)
	}
	// The table never changes once built, so its facts are measured once,
	// by one walk of its trees.
	return &fibHandle{
		instance: m.agent.Instance,
		options:  m.options,
		object:   object,
		facts:    routeshm.Facts(object),
	}, nil
}

func tableNexthop(nexthop *routepb.FIBNexthop) routeshm.Nexthop {
	return routeshm.Nexthop{
		DstMAC:  nexthop.GetDstMac().EUI48(),
		SrcMAC:  nexthop.GetSrcMac().EUI48(),
		Device:  nexthop.GetDevice(),
		Counter: nexthop.GetCounter(),
	}
}

// tableEntries yields the FIB ranges as the table build takes them, each
// converted in its turn into one reused entry.
//
// A range that does not parse yields as an invalid one, which the build
// refuses as an invalid table.
func tableEntries(entries []*routepb.FIBEntry) iter.Seq[routeshm.Entry] {
	return func(yield func(routeshm.Entry) bool) {
		var entry routeshm.Entry
		for _, request := range entries {
			// A failed parse leaves both ends invalid.
			entry.Start, entry.End, _ = request.GetRange().ToRange()
			entry.Nexthops = entry.Nexthops[:0]
			for _, nexthop := range request.GetNexthops() {
				entry.Nexthops = append(entry.Nexthops, tableNexthop(nexthop))
			}
			if !yield(entry) {
				return
			}
		}
	}
}

// tableHosts converts one host at a time. An invalid address reaches the
// builder as a zero address so the entire update is rejected.
func tableHosts(hosts []*routepb.FIBHost) iter.Seq[routeshm.Host] {
	return func(yield func(routeshm.Host) bool) {
		for _, host := range hosts {
			address, _ := host.GetAddress().ToAddr()
			if !yield(routeshm.Host{Address: address, Nexthop: tableNexthop(host.GetNexthop())}) {
				return
			}
		}
	}
}

func (m *backend) DeleteModule(name string) error {
	if err := cpconfig.DeleteModule(m.agent.Instance, moduleType, name, m.options...); err != nil {
		return fmt.Errorf("route module %q: %w", name, err)
	}
	return nil
}

func (m *backend) DeleteFIB(name string) error {
	if err := cpconfig.DeleteObject(m.agent.Instance, fibObjectType, name, m.options...); err != nil {
		return fmt.Errorf("route table %q: %w", name, err)
	}
	return nil
}

func (m *backend) ModuleCounters(name string, counterNames []string) ([]CounterView, error) {
	return m.counters(name, func(generation *zone.Generation, position zone.ModulePosition) ([]zone.Counter, error) {
		return generation.ModuleCounters(position, counterNames)
	})
}

func (m *backend) NexthopCounters(name string, counterNames []string) ([]CounterView, error) {
	return m.counters(name, func(generation *zone.Generation, position zone.ModulePosition) ([]zone.Counter, error) {
		return generation.ModuleObjectLinkCounters(position, fibObjectType, name, counterNames)
	})
}

// counters reads counters at every position the current generation runs
// the named config, all from one pin of that generation, through the
// supplied per-position read.
func (m *backend) counters(
	name string,
	read func(*zone.Generation, zone.ModulePosition) ([]zone.Counter, error),
) ([]CounterView, error) {
	generation, err := m.agent.Instance.Pin()
	if err != nil {
		return nil, err
	}
	defer generation.Release()

	var views []CounterView
	for position := range generation.ModulePositions(moduleType) {
		if position.ModuleName != name {
			continue
		}

		counters, err := read(generation, position)
		if err != nil {
			return nil, err
		}
		for _, counter := range counters {
			views = append(views, CounterView{
				Device:   position.Device,
				Pipeline: position.Pipeline,
				Function: position.Function,
				Chain:    position.Chain,
				Name:     counter.Name,
				Values:   counter.Values,
			})
		}
	}

	return views, nil
}

// moduleHandle owns a route module the backend built until its free
// succeeds.
type moduleHandle struct {
	instance *zone.Instance
	options  []cpconfig.UpdateOption
	module   *layout.CpModule
}

func (m *moduleHandle) Publish() error {
	if err := cpconfig.UpdateModules(m.instance, []*layout.CpModule{m.module}, m.options...); err != nil {
		return fmt.Errorf("failed to publish module config: %w", err)
	}
	return nil
}

// Free frees the module once no generation holds it.
//
// A refused free reports the module as still referenced and leaves the
// handle usable for a retry. Repeated calls after a success do nothing.
func (m *moduleHandle) Free() error {
	if m.module == nil {
		return nil
	}
	if err := routeshm.FreeModule(m.module); err != nil {
		return fmt.Errorf("failed to free module config: %w", err)
	}
	m.module = nil
	return nil
}

// fibHandle owns a route table object the backend built until its free
// succeeds, with the facts measured off it.
type fibHandle struct {
	instance *zone.Instance
	options  []cpconfig.UpdateOption
	object   *layout.CpObject
	facts    routeshm.TableFacts
}

func (m *fibHandle) Publish() error {
	if err := cpconfig.UpdateObjects(m.instance, []*layout.CpObject{m.object}, m.options...); err != nil {
		return fmt.Errorf("failed to publish fib object: %w", err)
	}
	return nil
}

func (m *fibHandle) ActiveNexthopCounterNames() []string {
	return slices.Clone(m.facts.CounterNames)
}

func (m *fibHandle) RouteCount() uint64 {
	return m.facts.Routes
}

func (m *fibHandle) FIBRangeCountV4() uint64 {
	return m.facts.RangesV4
}

func (m *fibHandle) FIBRangeCountV6() uint64 {
	return m.facts.RangesV6
}

func (m *fibHandle) HostCountV4() uint64 { return m.facts.HostsV4 }

func (m *fibHandle) HostCountV6() uint64 { return m.facts.HostsV6 }

// Free frees the table object once no generation holds it.
//
// A refused free reports the object as still referenced and leaves the
// handle usable for a retry. Repeated calls after a success do nothing.
func (m *fibHandle) Free() error {
	if m.object == nil {
		return nil
	}
	if err := routeshm.FreeFIB(m.object); err != nil {
		return fmt.Errorf("failed to free fib object: %w", err)
	}
	m.object = nil
	return nil
}

// HardwareRoute is the dataplane's Layer 2 forwarding identity.
//
// The type lives in the leaf hwroute package so that consumers needing only
// the identity, such as the route operator, do not link the shared-memory
// stack behind this package; the alias keeps this package's public API
// intact.
type HardwareRoute = hwroute.HardwareRoute

func newHardwareRoute(nh *routepb.FIBNexthop) HardwareRoute {
	return HardwareRoute{
		SourceMAC:      nh.GetSrcMac().EUI48(),
		DestinationMAC: nh.GetDstMac().EUI48(),
		Device:         nh.GetDevice(),
	}
}
