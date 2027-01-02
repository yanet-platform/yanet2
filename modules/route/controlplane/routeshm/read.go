//go:build linux && (amd64 || arm64)

package routeshm

import (
	"fmt"
	"net"
	"net/netip"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Published is what the current generation holds under a route config's
// name.
type Published struct {
	// Devices is the module's device table by index.
	Devices []string
	// FIB tells whether the table object is out.
	FIB bool
}

// ReadPublished reads the module of the name and whether its table object
// is out, both from one pinned generation, whichever agent published them.
//
// The error wraps cpconfig.ErrNotFound when the generation holds no route
// module of the name.
func ReadPublished(instance *zone.Instance, name string) (Published, error) {
	generation, err := instance.Pin()
	if err != nil {
		return Published{}, err
	}
	defer generation.Release()

	module := generation.LookupModule(moduleType, name)
	if module == nil {
		return Published{}, fmt.Errorf("route config %q: %w", name, cpconfig.ErrNotFound)
	}
	return Published{
		Devices: deviceTable(module),
		FIB:     generation.LookupObject(objectType, name) != nil,
	}, nil
}

// ReadFIB reads the ordinary ranges and direct hosts in one walk of
// a pinned generation.
//
// The ranges come IPv4 first, each a maximal run of keys mapped to one
// route list, with the list's nexthops: their MAC addresses, the name of
// their device in the published module's device table and their counter
// name. A nexthop the table cannot resolve reads zero MAC addresses, and
// a device past the module's table or a counter past the object's link
// counter registry or of none reads an empty name. The error wraps
// cpconfig.ErrNotFound when the generation holds no route module of the
// name or no table object for it.
func ReadFIB(instance *zone.Instance, name string) (FIB, error) {
	generation, err := instance.Pin()
	if err != nil {
		return FIB{}, err
	}
	defer generation.Release()

	module := generation.LookupModule(moduleType, name)
	if module == nil {
		return FIB{}, fmt.Errorf("route config %q: %w", name, cpconfig.ErrNotFound)
	}
	object := generation.LookupObject(objectType, name)
	if object == nil {
		return FIB{}, fmt.Errorf("route config %q has no table: %w", name, cpconfig.ErrNotFound)
	}

	devices := deviceTable(module)
	fibObject := fibObjectOf(object)
	table := newTableReader(fibObject)
	var result FIB
	if fibObject.HostCount != 0 {
		result.Hosts = make([]FIBHost, fibObject.HostCount)
	}
	readHop := func(route *layout.Route) FIBNexthop {
		nexthop := FIBNexthop{DstMAC: make(net.HardwareAddr, 6), SrcMAC: make(net.HardwareAddr, 6)}
		if route != nil {
			copy(nexthop.DstMAC, route.DstAddr.Addr[:])
			copy(nexthop.SrcMAC, route.SrcAddr.Addr[:])
			if route.DeviceId < uint64(len(devices)) {
				nexthop.Device = devices[route.DeviceId]
			}
			nexthop.Counter = table.CounterName(route.CounterId)
		}
		return nexthop
	}
	table.Ranges(func(idx uint32, key []byte, route uint32) {
		result.Hosts[idx] = FIBHost{Address: keyAddr(key), Nexthop: readHop(table.Route(uint64(route)))}
	}, func(family uint8, from, to []byte, list uint32) {
		routes := table.Members(list)
		nexthops := make([]FIBNexthop, len(routes))
		for idx, route := range routes {
			nexthops[idx] = readHop(route)
		}
		result.Entries = append(result.Entries, FIBEntry{
			AddressFamily: family,
			PrefixFrom:    keyAddr(from),
			PrefixTo:      keyAddr(to),
			Nexthops:      nexthops,
		})
	})
	return result, nil
}

// keyAddr returns the address of a 4- or 16-byte tree key.
func keyAddr(key []byte) netip.Addr {
	if len(key) == 4 {
		return netip.AddrFrom4([4]byte(key))
	}
	return netip.AddrFrom16([16]byte(key))
}

// TableFacts describes a built table or a snapshot of its visible entries.
type TableFacts struct {
	HostsV4  uint64
	HostsV6  uint64
	RangesV4 uint64
	RangesV6 uint64
	// Routes includes shadowed hardware routes at build time. A snapshot
	// can count only those still reachable through ranges or hosts.
	Routes uint64
}

// NexthopCounterNames returns the names of the counters the ranges and
// hosts of a published table reach, each once.
//
// The routes of a table the reading agent built name no other counter.
// Those of a table an earlier process left behind may, so its trees are
// walked if the routes name any.
func NexthopCounterNames(reader *agent.Agent, object *layout.CpObject) []string {
	table := newTableReader(fibObjectOf(object))
	reached := table.NamedCounters()
	if object.Entity.Agent.Get() != reader.Agent && slices.Contains(reached, true) {
		_, reached = table.Measure()
	}

	var names []string
	for id, ok := range reached {
		if ok {
			names = append(names, table.CounterName(uint64(id)))
		}
	}
	return names
}

// tableReader reads a route table object in place.
type tableReader struct {
	fib      *layout.RouteFib
	hosts    []layout.RouteHost
	routes   []layout.Route
	lists    []layout.RouteList
	indexes  []uint64
	counters *layout.CounterRegistry
}

// newTableReader returns a reader of the object's table and of the names
// of its link counter registry.
func newTableReader(object *layout.RouteFibObject) *tableReader {
	fib := &object.Fib
	registry := &object.CpObject.LinkCounterRegistry
	return &tableReader{
		fib:      fib,
		hosts:    sliceOf(object.Hosts.Get(), object.HostCount),
		routes:   sliceOf(fib.Routes.Get(), fib.RouteCount),
		lists:    sliceOf(fib.RouteLists.Get(), fib.RouteListCount),
		indexes:  sliceOf(fib.RouteIndexes.Get(), fib.RouteIndexCount),
		counters: registry,
	}
}

// Measure walks the trees once for the facts of the table and for whether
// a range or host reaches each counter, by counter ID.
func (m *tableReader) Measure() (TableFacts, []bool) {
	facts := TableFacts{Routes: uint64(len(m.routes))}
	reached := make([]bool, m.counters.Count)
	reach := func(route *layout.Route) {
		if route != nil && route.CounterId < uint64(len(reached)) {
			reached[route.CounterId] = true
		}
	}
	seen := map[uint32]struct{}{}
	m.Ranges(func(_ uint32, key []byte, route uint32) {
		reach(m.Route(uint64(route)))
		if len(key) == 4 {
			facts.HostsV4++
		} else {
			facts.HostsV6++
		}
	}, func(family uint8, _, _ []byte, list uint32) {
		if family == AddressFamilyIPv4 {
			facts.RangesV4++
		} else {
			facts.RangesV6++
		}
		if _, ok := seen[list]; ok || len(reached) == 0 {
			return
		}
		seen[list] = struct{}{}
		for _, route := range m.Members(list) {
			reach(route)
		}
	})
	return facts, reached
}

// NamedCounters tells for each counter, by its ID, whether a route names
// it.
func (m *tableReader) NamedCounters() []bool {
	if m.counters.Count == 0 {
		return nil
	}
	named := make([]bool, m.counters.Count)
	for _, route := range m.CountedRoutes() {
		if route.CounterId < uint64(len(named)) {
			named[route.CounterId] = true
		}
	}
	return named
}

// CountedRoutes returns the only routes that can name a counter: those of
// the entries, which come before the routes only a host uses.
func (m *tableReader) CountedRoutes() []layout.Route {
	return m.routes[:min(len(m.routes), MaxRoutes)]
}

// Ranges visits direct hosts separately from the remaining ordinary
// ranges. Each host ID maps exactly one address.
func (m *tableReader) Ranges(
	visitHost func(idx uint32, key []byte, route uint32),
	visit func(family uint8, from, to []byte, list uint32),
) {
	walk := func(tree *layout.Lpm, family uint8, keySize int) {
		lpm.Ranges(tree, keySize, func(from, to []byte, value uint32) {
			if uint64(value) >= uint64(len(m.lists)) {
				idx := value - uint32(len(m.lists))
				if uint64(idx) < uint64(len(m.hosts)) {
					visitHost(idx, from, m.hosts[idx].Route)
					return
				}
			}
			visit(family, from, to, value)
		})
	}
	walk(&m.fib.LpmV4, AddressFamilyIPv4, 4)
	walk(&m.fib.LpmV6, AddressFamilyIPv6, 16)
}

// Route returns the hardware route or nil for an out-of-range index.
func (m *tableReader) Route(idx uint64) *layout.Route {
	if idx >= uint64(len(m.routes)) {
		return nil
	}
	return &m.routes[idx]
}

// Members returns the routes of a route list: nil for a member that
// names no route, and none for a list the table does not hold.
//
// A member past the route indexes also reads nil.
func (m *tableReader) Members(list uint32) []*layout.Route {
	if uint64(list) >= uint64(len(m.lists)) {
		return nil
	}
	members := make([]*layout.Route, m.lists[list].Count)
	for idx := range members {
		position := m.lists[list].Start + uint64(idx)
		if position >= uint64(len(m.indexes)) {
			continue
		}
		members[idx] = m.Route(m.indexes[position])
	}
	return members
}

// CounterName returns the name of a per-nexthop counter, empty for no
// counter or one past the link counter registry.
func (m *tableReader) CounterName(id uint64) string {
	if id == layout.CounterInvalid || id >= m.counters.Count {
		return ""
	}
	return shm.String(m.counters.Counter(id).Name[:])
}
