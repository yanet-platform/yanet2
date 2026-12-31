//go:build linux && (amd64 || arm64)

package routeshm

import (
	"errors"
	"fmt"
	"iter"
	"math"
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/yanet2/common/go/bitset"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/hwroute"
)

const (
	objectType = "route_fib"
	objectSize = unsafe.Sizeof(layout.RouteFibObject{})
	// MaxRoutes limits the distinct hardware routes across ECMP lists.
	// Direct hosts do not use the bitset that indexes list members.
	MaxRoutes = bitset.MaxBits
)

var (
	// ErrInvalidTable marks a route table the build cannot take.
	ErrInvalidTable = errors.New("invalid route table")
	// ErrTooManyNexthops marks a route table that resolves to more
	// distinct hardware routes than the ECMP lists index.
	ErrTooManyNexthops = errors.New("too many distinct nexthops")
)

// Nexthop is a neighbour a range forwards to: the MAC addresses a packet
// leaves with, the device it leaves through and the name of the counter
// that counts it, none for an empty name.
type Nexthop struct {
	DstMAC  [6]byte
	SrcMAC  [6]byte
	Device  string
	Counter string
}

// Entry maps the addresses from the start through the end, both of one
// family, to its nexthops, among which a packet's hash picks one.
type Entry struct {
	Start    netip.Addr
	End      netip.Addr
	Nexthops []Nexthop
}

// Host forwards one address directly, without an ECMP list or a
// separate counter. Each address must be unique within an update.
type Host struct {
	Address netip.Addr
	Nexthop Nexthop
}

// NewFIB builds a route table object in the agent's memory and returns it
// with its facts.
//
// The object name is checked, and a nil entry iterator refused as an invalid
// table, before anything is allocated; the one walk then checks each entry
// in its turn: a bad range or a device empty or absent from the device
// table given by index is an invalid table, a counter name a field cannot
// hold whole an invalid name, more than MaxRoutes distinct ECMP routes
// too many nexthops, an exhausted agent the allocator's out-of-memory
// error. A hardware route counts under the counter of the first nexthop
// naming it; the counters of its later nexthops are neither checked nor
// used. Any failure frees all the build took. The table holds the entries
// yielded, so an iterator that cannot convert one yields it with an
// invalid range rather than stopping; it may convert each in place,
// reusing its nexthops, as no entry is kept past its turn.
//
// Hosts are consumed once after the entries, in any address family order.
// A nil host iterator means there are no direct hosts. A route of the built
// table names a counter only if a range or host reaches that counter.
func NewFIB(
	owner *agent.Agent,
	name string,
	devices []string,
	entries iter.Seq[Entry],
	hosts iter.Seq[Host],
) (_ *layout.CpObject, _ TableFacts, err error) {
	if err := cpconfig.CheckObjectNames(objectType, name); err != nil {
		return nil, TableFacts{}, err
	}
	if entries == nil {
		return nil, TableFacts{}, fmt.Errorf("route table %q: %w: no entries given", name, ErrInvalidTable)
	}

	context := &owner.Agent.MemoryContext
	object := (*layout.RouteFibObject)(shmalloc.ContextAlloc(context, objectSize))
	if object == nil {
		return nil, TableFacts{}, fmt.Errorf("allocate route table %q: %w", name, shmalloc.ErrNoMemory)
	}
	*object = layout.RouteFibObject{}
	if err := cpconfig.InitObject(&object.CpObject, owner, objectType, name); err != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(object), objectSize)
		return nil, TableFacts{}, err
	}
	// No registry or generation has seen the object, so a failure
	// destroys it at once: every free of the walk is safe on a part the
	// build left zeroed.
	defer func() {
		if err != nil {
			destroyFIB(object)
		}
	}()

	if err := fillTable(object, devices, entries, hosts); err != nil {
		return nil, TableFacts{}, fmt.Errorf("route table %q: %w", name, err)
	}
	return &object.CpObject, dropUnreachedCounters(object), nil
}

// dropUnreachedCounters takes every counter no range or host reaches off
// the routes naming it and returns the facts the same walk measured.
//
// The counter stays registered, so a nexthop that a later table reaches
// again keeps its totals.
func dropUnreachedCounters(object *layout.RouteFibObject) TableFacts {
	table := newTableReader(object)
	facts, reached := table.Measure()
	routes := table.CountedRoutes()
	for idx := range routes {
		if id := routes[idx].CounterId; id != layout.CounterInvalid && !reached[id] {
			routes[idx].CounterId = layout.CounterInvalid
		}
	}
	return facts
}

// fillTable walks the entries once, appending routes and lists and
// mapping ranges in entry order into prefix trees in Go memory, then
// builds the object's trees at their final size.
//
// A new hardware route registers its counter and is appended, a new set
// of routes is appended as a list of its members in ascending order, and
// the range maps to its list over earlier ones. An entry without nexthops
// maps nothing. Routes and lists are numbered in the order the entries
// first name them. A failure leaves what it built for the destroy.
func fillTable(
	object *layout.RouteFibObject,
	devices []string,
	entries iter.Seq[Entry],
	hosts iter.Seq[Host],
) error {
	entity := &object.CpObject.Entity
	fib := &object.Fib
	tree4, tree6 := lpm.NewBuilder(), lpm.NewBuilder()

	deviceIndex := make(map[string]uint64, len(devices))
	for idx, device := range devices {
		deviceIndex[device] = uint64(idx)
	}
	routeIndex := map[hwroute.HardwareRoute]uint32{}
	routeFor := func(nexthop *Nexthop, limit uint32) (uint32, error) {
		identity := hwroute.HardwareRoute{
			SourceMAC:      nexthop.SrcMAC,
			DestinationMAC: nexthop.DstMAC,
			Device:         nexthop.Device,
		}
		route, ok := routeIndex[identity]
		if !ok {
			if uint64(len(routeIndex)) >= uint64(limit) {
				return 0, fmt.Errorf("%w: a route table indexes at most %d", ErrTooManyNexthops, limit)
			}
			// The first nexthop of a hardware route names its counter.
			if err := addRoute(object, deviceIndex, nexthop); err != nil {
				return 0, err
			}
			route = uint32(len(routeIndex))
			routeIndex[identity] = route
		}
		return route, nil
	}
	listIndex := map[bitset.TinyBitset]uint32{}
	var fromKey, toKey [16]byte
	idx := -1
	for entry := range entries {
		idx++
		if err := checkRange(entry.Start, entry.End); err != nil {
			return fmt.Errorf("entry %d: %w", idx, err)
		}

		key := bitset.TinyBitset{}
		for nh := range entry.Nexthops {
			nexthop := &entry.Nexthops[nh]
			route, err := routeFor(nexthop, MaxRoutes)
			if err != nil {
				return fmt.Errorf("entry %d: %w", idx, err)
			}
			key.Insert(route)
		}
		if key.Count() == 0 {
			continue
		}

		list, ok := listIndex[key]
		if !ok {
			if err := addList(object, &key); err != nil {
				return fmt.Errorf("entry %d: %w", idx, err)
			}
			list = uint32(len(listIndex))
			listIndex[key] = list
		}
		tree, from, to := tree6, fromKey[:], toKey[:]
		if entry.Start.Is4() {
			start, end := entry.Start.As4(), entry.End.As4()
			tree, from, to = tree4, start[:], end[:]
		} else {
			fromKey, toKey = entry.Start.As16(), entry.End.As16()
		}
		if err := tree.Insert(from, to, list); err != nil {
			return fmt.Errorf("insert range [%s, %s]: %w", entry.Start, entry.End, err)
		}
	}
	// Host IDs follow the final list ID. Their hardware routes can share
	// an entry's counter, but never need a bit in the ECMP set.
	if hosts != nil {
		idx := -1
		for host := range hosts {
			idx++
			if !host.Address.IsValid() || host.Nexthop.Counter != "" {
				return fmt.Errorf("host %d: %w", idx, ErrInvalidTable)
			}
			tree := tree6
			if host.Address.Is4() {
				tree = tree4
			}
			key := host.Address.AsSlice()
			if value := tree.Lookup(key); value != lpm.InvalidValue && uint64(value) >= fib.RouteListCount {
				return fmt.Errorf("host %d: %w: duplicate address %s", idx, ErrInvalidTable, host.Address)
			}
			route, err := routeFor(&host.Nexthop, math.MaxUint32)
			if err != nil {
				return fmt.Errorf("host %d: %w", idx, err)
			}
			if err := addHost(object, tree, key, route); err != nil {
				return fmt.Errorf("host %s: %w", host.Address, err)
			}
		}
	}
	if err := tree4.Build(&fib.LpmV4, entity, "lpm_v4"); err != nil {
		return err
	}
	return tree6.Build(&fib.LpmV6, entity, "lpm_v6")
}

// addHost assigns a new host ID to one address, overriding any route.
func addHost(object *layout.RouteFibObject, tree *lpm.Builder, key []byte, route uint32) error {
	id := object.Fib.RouteListCount + object.HostCount
	if id >= uint64(lpm.InvalidValue) {
		return fmt.Errorf("%w: no LPM values left", ErrInvalidTable)
	}
	if err := tree.Insert(key, key, uint32(id)); err != nil {
		return err
	}
	hosts := object.Hosts.Get()
	if !shmalloc.ExpandArray(&object.CpObject.Entity.MemoryContext, &hosts, &object.HostCount) {
		return fmt.Errorf("grow the hosts: %w", shmalloc.ErrNoMemory)
	}
	object.Hosts.Set(hosts)
	unsafe.Slice(hosts, object.HostCount)[object.HostCount-1] = layout.RouteHost{Route: route}
	return nil
}

// checkRange checks that a range's ends are addresses of one family, the
// start not after the end, an IPv4-mapped address being IPv6.
func checkRange(start, end netip.Addr) error {
	switch {
	case !start.IsValid() || !end.IsValid():
		return fmt.Errorf("%w: range [%s, %s] of an invalid address", ErrInvalidTable, start, end)
	case start.Is4() != end.Is4():
		return fmt.Errorf("%w: range [%s, %s] of two address families", ErrInvalidTable, start, end)
	case start.Compare(end) > 0:
		return fmt.Errorf("%w: range start %s is after its end %s", ErrInvalidTable, start, end)
	}
	return nil
}

// addRoute resolves a nexthop's device, registers its counter, if it has
// one, and appends its route.
//
// The counter registers first, so a failed append leaves at most a
// counter name nothing references.
func addRoute(object *layout.RouteFibObject, deviceIndex map[string]uint64, nexthop *Nexthop) error {
	device, ok := deviceIndex[nexthop.Device]
	if !ok || nexthop.Device == "" {
		return fmt.Errorf("%w: device %q is not in the module's device table", ErrInvalidTable, nexthop.Device)
	}
	counter := layout.CounterInvalid
	if nexthop.Counter != "" {
		var err error
		if counter, err = cpconfig.RegisterCounter(&object.CpObject.LinkCounterRegistry, nexthop.Counter, counterSize); err != nil {
			return fmt.Errorf("register counter %q: %w", nexthop.Counter, err)
		}
	}

	fib := &object.Fib
	routes := fib.Routes.Get()
	if !shmalloc.ExpandArray(&object.CpObject.Entity.MemoryContext, &routes, &fib.RouteCount) {
		return fmt.Errorf("grow the routes: %w", shmalloc.ErrNoMemory)
	}
	fib.Routes.Set(routes)
	unsafe.Slice(routes, fib.RouteCount)[fib.RouteCount-1] = layout.Route{
		DstAddr:   layout.EtherAddr{Addr: nexthop.DstMAC},
		SrcAddr:   layout.EtherAddr{Addr: nexthop.SrcMAC},
		DeviceId:  device,
		CounterId: counter,
	}
	return nil
}

// addList appends the indexes of a set of routes one by one in ascending
// order, then the list of them.
//
// The table names each grown array at once, so a later failure leaves no
// moved block behind.
func addList(object *layout.RouteFibObject, members *bitset.TinyBitset) error {
	context := &object.CpObject.Entity.MemoryContext
	fib := &object.Fib
	start := fib.RouteIndexCount
	indexes := fib.RouteIndexes.Get()
	for member := range members.Iter() {
		if !shmalloc.ExpandArray(context, &indexes, &fib.RouteIndexCount) {
			return fmt.Errorf("grow the route indexes: %w", shmalloc.ErrNoMemory)
		}
		fib.RouteIndexes.Set(indexes)
		unsafe.Slice(indexes, fib.RouteIndexCount)[fib.RouteIndexCount-1] = uint64(member)
	}

	lists := fib.RouteLists.Get()
	if !shmalloc.ExpandArray(context, &lists, &fib.RouteListCount) {
		return fmt.Errorf("grow the route lists: %w", shmalloc.ErrNoMemory)
	}
	fib.RouteLists.Set(lists)
	unsafe.Slice(lists, fib.RouteListCount)[fib.RouteListCount-1] = layout.RouteList{
		Start: start,
		Count: uint64(members.Count()),
	}
	return nil
}

// FreeFIB frees a route table object no generation holds.
//
// One a generation holds is refused as still referenced, and nothing is
// freed. The release of the agent's hold reclaims the agent when a later
// attach superseded it during the free.
func FreeFIB(object *layout.CpObject) error {
	if err := cpconfig.TryDestroyObject(object); err != nil {
		return err
	}
	owner := object.Entity.Agent.Get()
	destroyFIB(fibObjectOf(object))
	cpconfig.DestroyReleased(owner)
	return nil
}

// fibObjectOf returns the route table object an object header opens.
func fibObjectOf(object *layout.CpObject) *layout.RouteFibObject {
	offset := unsafe.Offsetof(layout.RouteFibObject{}.CpObject)
	return (*layout.RouteFibObject)(unsafe.Add(unsafe.Pointer(object), -int(offset)))
}

// destroyFIB frees a route table object's routes, route lists and route
// indexes at the capacity they grew to, its IPv6 and IPv4 trees, its
// header and its block.
//
// Every free is safe on a part left zeroed, so an object whose build
// failed part way takes the same walk.
func destroyFIB(object *layout.RouteFibObject) {
	context := &object.CpObject.Entity.MemoryContext
	fib := &object.Fib
	shmalloc.FreeExpArray(context, object.Hosts.Get(), object.HostCount)
	shmalloc.FreeExpArray(context, fib.Routes.Get(), fib.RouteCount)
	shmalloc.FreeExpArray(context, fib.RouteLists.Get(), fib.RouteListCount)
	shmalloc.FreeExpArray(context, fib.RouteIndexes.Get(), fib.RouteIndexCount)
	lpm.Free(&fib.LpmV6)
	lpm.Free(&fib.LpmV4)

	owner := object.CpObject.Entity.Agent.Get()
	cpconfig.FiniObject(&object.CpObject)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), objectSize)
}
