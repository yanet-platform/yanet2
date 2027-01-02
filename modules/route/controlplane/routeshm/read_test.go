//go:build linux && (amd64 || arm64)

package routeshm_test

import (
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routeshm"
)

// fibHop returns the nexthop a published table reads back for the
// neighbour of that number on the device, under the counter name.
func fibHop(number byte, device, counter string) routeshm.FIBNexthop {
	destination := neighbour(number)
	return routeshm.FIBNexthop{
		DstMAC:  net.HardwareAddr(destination[:]),
		SrcMAC:  net.HardwareAddr(local[:]),
		Device:  device,
		Counter: counter,
	}
}

// fibEntry returns the entry a published table reads back for a range of
// the family, from the first address through the last.
func fibEntry(family uint8, from, to string, nexthops ...routeshm.FIBNexthop) routeshm.FIBEntry {
	return routeshm.FIBEntry{
		AddressFamily: family,
		PrefixFrom:    netip.MustParseAddr(from),
		PrefixTo:      netip.MustParseAddr(to),
		Nexthops:      nexthops,
	}
}

// Test_ReadPublished_ReadsModuleAndTable verifies that the published read
// reports the module's device table by index and whether its table is
// out, and an unknown config as not found.
//
// A table no module links is not a config.
func Test_ReadPublished_ReadsModuleAndTable(t *testing.T) {
	dataplane := newRouteDataplane(t)
	instance := dataplane.Instance()
	dataplane.publish(t, "route0", []string{"port2", "port1"})
	object, _, err := routeshm.NewFIB(dataplane.owner, "orphan", nil, slices.Values([]routeshm.Entry(nil)), nil)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{object}, dataplane.deliver()))

	published, err := routeshm.ReadPublished(instance, "route0")

	require.NoError(t, err)
	require.Equal(t, routeshm.Published{Devices: []string{"", "port2", "port1"}, FIB: true}, published)
	for _, name := range []string{"missing", "orphan"} {
		_, err = routeshm.ReadPublished(instance, name)
		require.ErrorIs(t, err, cpconfig.ErrNotFound, "config %q", name)
	}
}

// Test_ReadFIB_RefusesUnknownConfig verifies that reading the table of a
// config the generation does not hold reports it as not found.
func Test_ReadFIB_RefusesUnknownConfig(t *testing.T) {
	dataplane := newRouteDataplane(t)
	dataplane.publish(t, "route0", nil)

	_, err := routeshm.ReadFIB(dataplane.Instance(), "missing")

	require.ErrorIs(t, err, cpconfig.ErrNotFound)
}

// Test_ReadFIB_WalksBackTable verifies that a published table reads back
// the ranges and nexthops it was built of, IPv4 first, with each
// nexthop's device name and counter name.
//
// The facts of the table count the ranges of each family and its routes.
func Test_ReadFIB_WalksBackTable(t *testing.T) {
	dataplane := newRouteDataplane(t)
	_, _, facts := dataplane.publish(t, "route0", []string{"port1", "port2"},
		prefixEntry("10.0.0.0/24", hop(0x0a, "port1", "nexthop_a"), hop(0x0b, "port2", "")),
		prefixEntry("fd00::/16", hop(0x0b, "port2", "")),
	)

	snapshot, err := routeshm.ReadFIB(dataplane.Instance(), "route0")

	require.NoError(t, err)
	require.Equal(t, []routeshm.FIBEntry{
		fibEntry(routeshm.AddressFamilyIPv4, "10.0.0.0", "10.0.0.255", fibHop(0x0a, "port1", "nexthop_a"), fibHop(0x0b, "port2", "")),
		fibEntry(routeshm.AddressFamilyIPv6, "fd00::", "fd00:ffff:ffff:ffff:ffff:ffff:ffff:ffff", fibHop(0x0b, "port2", "")),
	}, snapshot.Entries)
	require.Equal(t, routeshm.TableFacts{RangesV4: 1, RangesV6: 1, Routes: 2}, facts)
}

// Test_ReadFIB_WalksMaximalRanges verifies that the read merges the
// keys of one route list into maximal ranges across nesting, overlap and
// page boundaries, and splits them where a later entry overwrote them or
// no entry mapped them.
//
// Neighbouring entries of one nexthop set share a list, so they read as
// one range; a set of the same members in another order is the same set.
func Test_ReadFIB_WalksMaximalRanges(t *testing.T) {
	a, b := hop(0x0a, "port1", ""), hop(0x0b, "port2", "")
	dataplane := newRouteDataplane(t)
	_, _, facts := dataplane.publish(t, "route0", []string{"port1", "port2"},
		prefixEntry("0.0.0.0/0", a),
		prefixEntry("10.0.0.0/8", a, b),
		prefixEntry("10.1.0.0/16", a),
		prefixEntry("10.2.0.255/32", b, a),
		prefixEntry("10.2.1.0/32", a, b),
		prefixEntry("2001:db8::1/128", b),
		prefixEntry("2001:db8::2/128", b),
	)

	snapshot, err := routeshm.ReadFIB(dataplane.Instance(), "route0")

	require.NoError(t, err)
	both := []routeshm.FIBNexthop{fibHop(0x0a, "port1", ""), fibHop(0x0b, "port2", "")}
	require.Equal(t, []routeshm.FIBEntry{
		fibEntry(routeshm.AddressFamilyIPv4, "0.0.0.0", "9.255.255.255", fibHop(0x0a, "port1", "")),
		fibEntry(routeshm.AddressFamilyIPv4, "10.0.0.0", "10.0.255.255", both...),
		fibEntry(routeshm.AddressFamilyIPv4, "10.1.0.0", "10.1.255.255", fibHop(0x0a, "port1", "")),
		fibEntry(routeshm.AddressFamilyIPv4, "10.2.0.0", "10.255.255.255", both...),
		fibEntry(routeshm.AddressFamilyIPv4, "11.0.0.0", "255.255.255.255", fibHop(0x0a, "port1", "")),
		fibEntry(routeshm.AddressFamilyIPv6, "2001:db8::1", "2001:db8::2", fibHop(0x0b, "port2", "")),
	}, snapshot.Entries)
	require.EqualValues(t, 5, facts.RangesV4)
	require.EqualValues(t, 1, facts.RangesV6)
}

// Test_ReadFIB_OutOfRangeReadsEmpty verifies that what a table names past
// the module's or its own tables reads empty.
//
// A device past the module's device table reads no name; a counter past
// the link counter registry reads no name; a member naming no route reads
// zero MAC addresses and no names; a range mapped to a list the table
// does not hold reads no nexthops.
func Test_ReadFIB_OutOfRangeReadsEmpty(t *testing.T) {
	dataplane := newRouteDataplane(t)
	instance := dataplane.Instance()
	module, _, err := routeshm.NewModule(dataplane.owner, "route0", []string{"port1"})
	require.NoError(t, err)
	object, _, err := routeshm.NewFIB(dataplane.owner, "route0", []string{"", "port1", "port2"}, slices.Values([]routeshm.Entry{
		prefixEntry("10.0.0.0/24", hop(0x0a, "port1", "nexthop_a")),
		prefixEntry("10.0.1.0/24", hop(0x0b, "port2", "nexthop_b")),
		prefixEntry("10.0.2.0/24", hop(0x0c, "port1", "nexthop_c"), hop(0x0a, "port1", "")),
	}), nil)
	require.NoError(t, err)
	fib := &fibObjectOf(object).Fib
	routes := sliceOf(fib.Routes.Get(), fib.RouteCount)
	routes[0].CounterId = 5
	indexes := sliceOf(fib.RouteIndexes.Get(), fib.RouteIndexCount)
	indexes[len(indexes)-1] = fib.RouteCount
	// The IPv4 tree is rebuilt with a range mapped to a list past the
	// table's.
	tree := lpm.NewBuilder()
	for list, prefix := range []string{"10.0.0.0/24", "10.0.1.0/24", "10.0.2.0/24"} {
		require.NoError(t, tree.InsertPrefix(netip.MustParsePrefix(prefix), uint32(list)))
	}
	require.NoError(t, tree.InsertPrefix(netip.MustParsePrefix("192.0.2.0/24"), 7))
	lpm.Free(&fib.LpmV4)
	require.NoError(t, tree.Build(&fib.LpmV4, &object.Entity, "lpm_v4"))
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{object}, dataplane.deliver()))
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))

	snapshot, err := routeshm.ReadFIB(instance, "route0")

	require.NoError(t, err)
	unresolved := routeshm.FIBNexthop{DstMAC: make(net.HardwareAddr, 6), SrcMAC: make(net.HardwareAddr, 6)}
	require.Equal(t, []routeshm.FIBEntry{
		fibEntry(routeshm.AddressFamilyIPv4, "10.0.0.0", "10.0.0.255", fibHop(0x0a, "port1", "")),
		fibEntry(routeshm.AddressFamilyIPv4, "10.0.1.0", "10.0.1.255", fibHop(0x0b, "", "nexthop_b")),
		fibEntry(routeshm.AddressFamilyIPv4, "10.0.2.0", "10.0.2.255", fibHop(0x0a, "port1", ""), unresolved),
		{
			AddressFamily: routeshm.AddressFamilyIPv4,
			PrefixFrom:    netip.MustParseAddr("192.0.2.0"),
			PrefixTo:      netip.MustParseAddr("192.0.2.255"),
			Nexthops:      []routeshm.FIBNexthop{},
		},
	}, snapshot.Entries)
}

// Test_NexthopCounterNames_ListsReachedCounters verifies that the names are
// those of the counters a range or host of the table reaches, each once.
//
// A table of another agent reads the same as one of the reading agent, even
// if a covered route still names its counter, and stays as published.
func Test_NexthopCounterNames_ListsReachedCounters(t *testing.T) {
	covered := prefixEntry("10.0.0.0/24", hop(0x0a, "port0", "nexthop_covered"))
	covering := prefixEntry("10.0.0.0/16", hop(0x0b, "port1", "nexthop_covering"))
	coveredHost := routeshm.Host{Address: netip.MustParseAddr("192.0.2.1"), Nexthop: hop(0x0a, "port0", "")}
	lastCounted := distinctRoutes(routeshm.MaxRoutes)
	lastCounted[routeshm.MaxRoutes-1].Nexthops[0].Counter = "nexthop_last"
	// Every host has a route of its own, together as many as entries may have.
	manyHosts := make([]routeshm.Host, routeshm.MaxRoutes)
	for idx := range manyHosts {
		manyHosts[idx] = routeshm.Host{
			Address: netip.AddrFrom4([4]byte{198, 18, byte(idx >> 8), byte(idx)}),
			Nexthop: routeshm.Nexthop{DstMAC: [6]byte{0x06, 0, 0, 0, byte(idx >> 8), byte(idx)}, SrcMAC: local, Device: "port0"},
		}
	}
	cases := []struct {
		name    string
		entries []routeshm.Entry
		hosts   []routeshm.Host
		want    []string
	}{
		{
			name:    "a covered nexthop",
			entries: []routeshm.Entry{covered, covering},
			want:    []string{"nexthop_covering"},
		},
		{
			name:    "a covered nexthop of a host",
			entries: []routeshm.Entry{covered, covering},
			hosts:   append(manyHosts, coveredHost),
			want:    []string{"nexthop_covered", "nexthop_covering"},
		},
		{
			name:    "a covered nexthop counted with another",
			entries: []routeshm.Entry{covered, covering, prefixEntry("fd00::/16", hop(0x0c, "port0", "nexthop_covered"))},
			want:    []string{"nexthop_covered", "nexthop_covering"},
		},
		{
			name:    "a covered nexthop and hosts of others",
			entries: []routeshm.Entry{covered, covering},
			hosts:   manyHosts,
			want:    []string{"nexthop_covering"},
		},
		{
			name:    "the last nexthop entries may have",
			entries: lastCounted,
			hosts:   manyHosts,
			want:    []string{"nexthop_last"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner(16 * datasize.MB)
			object, _, err := routeshm.NewFIB(owner, "route0", tableDevices, slices.Values(tc.entries), slices.Values(tc.hosts))
			require.NoError(t, err)

			require.Equal(t, tc.want, routeshm.NexthopCounterNames(owner, object))

			fib := &fibObjectOf(object).Fib
			routes := sliceOf(fib.Routes.Get(), fib.RouteCount)
			routes[0].CounterId = 0
			published := slices.Clone(routes)
			require.Equal(t, tc.want, routeshm.NexthopCounterNames(&agent.Agent{Agent: &layout.Agent{}}, object))
			require.Equal(t, published, routes)
		})
	}
}
