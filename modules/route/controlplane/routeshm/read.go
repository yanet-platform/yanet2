//go:build linux && (amd64 || arm64)

package routeshm

import (
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"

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

// Entries reads the published table of the name, as route_snapshot_open
// and the walk of its table read it, from one pinned generation.
//
// The ranges come IPv4 first, each a maximal run of keys mapped to one
// route list, with the list's nexthops: their MAC addresses, the name of
// their device in the published module's device table and their counter
// name. A nexthop the table cannot resolve reads zero MAC addresses, and
// a device past the module's table or a counter past the object's link
// counter registry or of none reads an empty name. The error wraps
// cpconfig.ErrNotFound when the generation holds no route module of the
// name or no table object for it.
func Entries(instance *zone.Instance, name string) ([]FIBEntry, error) {
	generation, err := instance.Pin()
	if err != nil {
		return nil, err
	}
	defer generation.Release()

	module := generation.LookupModule(moduleType, name)
	if module == nil {
		return nil, fmt.Errorf("route config %q: %w", name, cpconfig.ErrNotFound)
	}
	object := generation.LookupObject(objectType, name)
	if object == nil {
		return nil, fmt.Errorf("route config %q has no table: %w", name, cpconfig.ErrNotFound)
	}

	devices := deviceTable(module)
	table := newTableReader(fibObjectOf(object))
	var entries []FIBEntry
	table.Ranges(func(family uint8, from, to []byte, list uint32) {
		routes := table.Members(list)
		nexthops := make([]FIBNexthop, len(routes))
		for idx, route := range routes {
			nexthop := FIBNexthop{DstMAC: make(net.HardwareAddr, 6), SrcMAC: make(net.HardwareAddr, 6)}
			if route != nil {
				copy(nexthop.DstMAC, route.DstAddr.Addr[:])
				copy(nexthop.SrcMAC, route.SrcAddr.Addr[:])
				if route.DeviceId < uint64(len(devices)) {
					nexthop.Device = devices[route.DeviceId]
				}
				nexthop.Counter = table.CounterName(route.CounterId)
			}
			nexthops[idx] = nexthop
		}
		entries = append(entries, FIBEntry{
			AddressFamily: family,
			PrefixFrom:    keyAddr(from),
			PrefixTo:      keyAddr(to),
			Nexthops:      nexthops,
		})
	})
	return entries, nil
}

// keyAddr returns the address of a 4- or 16-byte tree key.
func keyAddr(key []byte) netip.Addr {
	if len(key) == 4 {
		return netip.AddrFrom4([4]byte(key))
	}
	return netip.AddrFrom16([16]byte(key))
}

// TableFacts is what a route table holds, measured by the walk its
// published entries are read by.
type TableFacts struct {
	RangesV4 uint64
	RangesV6 uint64
	// Routes is the count of distinct hardware routes the table holds,
	// those no range reaches any more included.
	Routes uint64
	// CounterNames are the sorted per-nexthop counter names the ranges
	// reach.
	CounterNames []string
}

// Facts measures a route table object NewFIB built.
func Facts(object *layout.CpObject) TableFacts {
	fibObject := fibObjectOf(object)
	table := newTableReader(fibObject)
	facts := TableFacts{Routes: fibObject.Fib.RouteCount}
	names := map[string]struct{}{}
	seen := map[uint32]struct{}{}
	table.Ranges(func(family uint8, _, _ []byte, list uint32) {
		if family == AddressFamilyIPv4 {
			facts.RangesV4++
		} else {
			facts.RangesV6++
		}
		if _, ok := seen[list]; ok {
			return
		}
		seen[list] = struct{}{}
		for _, route := range table.Members(list) {
			if route == nil {
				continue
			}
			if name := table.CounterName(route.CounterId); name != "" {
				names[name] = struct{}{}
			}
		}
	})
	facts.CounterNames = slices.Sorted(maps.Keys(names))
	return facts
}

// tableReader reads a route table object in place.
type tableReader struct {
	fib      *layout.RouteFib
	routes   []layout.Route
	lists    []layout.RouteList
	indexes  []uint64
	counters []layout.Counter
}

// newTableReader returns a reader of the object's table and of the names
// of its link counter registry.
func newTableReader(object *layout.RouteFibObject) *tableReader {
	fib := &object.Fib
	registry := &object.CpObject.LinkCounterRegistry
	return &tableReader{
		fib:      fib,
		routes:   sliceOf(fib.Routes.Get(), fib.RouteCount),
		lists:    sliceOf(fib.RouteLists.Get(), fib.RouteListCount),
		indexes:  sliceOf(fib.RouteIndexes.Get(), fib.RouteIndexCount),
		counters: sliceOf(registry.Names.Get(), registry.Count),
	}
}

// Ranges calls visit with every range of the IPv4 tree, then of the IPv6
// one, with its address family and route list, as route_fib_iter_next
// walks them.
func (m *tableReader) Ranges(visit func(family uint8, from, to []byte, list uint32)) {
	lpm.Ranges(&m.fib.LpmV4, 4, func(from, to []byte, list uint32) {
		visit(AddressFamilyIPv4, from, to, list)
	})
	lpm.Ranges(&m.fib.LpmV6, 16, func(from, to []byte, list uint32) {
		visit(AddressFamilyIPv6, from, to, list)
	})
}

// Members returns the routes of a route list, as route_fib_resolve_route
// resolves them: nil for a member that names no route, and none for a
// list the table does not hold.
//
// A member past the route indexes also reads nil, where C would read past
// the array.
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
		if route := m.indexes[position]; route < uint64(len(m.routes)) {
			members[idx] = &m.routes[route]
		}
	}
	return members
}

// CounterName returns the name of a per-nexthop counter, empty for no
// counter or one past the link counter registry, as
// route_fib_object_counter_name does.
func (m *tableReader) CounterName(id uint64) string {
	if id == layout.CounterInvalid || id >= uint64(len(m.counters)) {
		return ""
	}
	return shm.String(m.counters[id].Name[:])
}
