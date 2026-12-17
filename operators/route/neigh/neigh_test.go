package neigh_test

import (
	"maps"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/yanet-platform/yanet2/common/go/rcucache"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
)

// Test_FilterByDevices_Eligibility verifies that the compatibility helper
// preserves full entries and never mutates the supplied neighbour snapshot.
func Test_FilterByDevices_Eligibility(t *testing.T) {
	entries := map[neigh.Key]neigh.NeighbourEntry{
		{Addr: netip.MustParseAddr("192.0.2.1")}: {HardwareRoute: neigh.HardwareRoute{Device: "eth0"}},
		{Addr: netip.MustParseAddr("192.0.2.2")}: {HardwareRoute: neigh.HardwareRoute{Device: "eth1"}},
	}
	for address, entry := range entries {
		entry.NextHop = address.Addr
		entry.Source = "static"
		entry.Priority = 100
		entry.State = neigh.NeighbourStatePermanent
		entry.UpdatedAt = time.Unix(1_700_000_000, 123_456_789).UTC()
		entry.HardwareRoute.SourceMAC = [6]byte{2, 0, 0, 0, 0, 1}
		entry.HardwareRoute.DestinationMAC = [6]byte{2, 0, 0, 0, 0, 2}
		entries[address] = entry
	}
	for _, tc := range []struct {
		name      string
		devices   []string
		addresses []string
	}{
		{name: "unrestricted view preserves every entry", addresses: []string{"192.0.2.1", "192.0.2.2"}},
		{name: "restricted view preserves only matching entries", devices: []string{"eth0"}, addresses: []string{"192.0.2.1"}},
		{name: "unknown device excludes every entry", devices: []string{"eth2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := rcucache.NewCache(maps.Clone(entries)).View()
			filtered := neigh.FilterByDevices(view, tc.devices)
			require.Equal(t, len(tc.addresses), filtered.Len())
			for _, address := range tc.addresses {
				key := neigh.Key{Addr: netip.MustParseAddr(address)}
				entry, ok := filtered.Lookup(key)
				require.True(t, ok)
				require.Equal(t, entries[key], entry)
			}
			for address, expected := range entries {
				entry, ok := view.Lookup(address)
				require.True(t, ok)
				require.Equal(t, expected, entry)
			}
		})
	}
}

// fakeKernelTable is a neigh.KernelTable backed by fixed link and neighbour
// lists instead of a live netlink socket.
type fakeKernelTable struct {
	links  []netlink.Link
	neighs []netlink.Neigh
}

// TestNeighMonitorSharedAddress verifies that device mapping preserves both
// Linux interface indices even when the mapped device is shared.
func TestNeighMonitorSharedAddress(t *testing.T) {
	addr := netip.MustParseAddr("fe80::2")
	table := neigh.NewNeighTable()
	source, err := table.CreateSource("kernel", 100, true)
	require.NoError(t, err)
	var kernel fakeKernelTable
	for index, name := range map[int]string{1: "eth0", 2: "eth1"} {
		kernel.links = append(kernel.links, &netlink.Device{
			Index: index, Name: name, HardwareAddr: net.HardwareAddr{2, 0, 0, 0, 1, byte(index)},
		})
		kernel.neighs = append(kernel.neighs, netlink.Neigh{
			LinkIndex: index, IP: addr.AsSlice(), State: netlink.NUD_REACHABLE,
			HardwareAddr: net.HardwareAddr{2, 0, 0, 0, 2, byte(index)},
		})
	}
	neigh.NewNeighMonitor(table, source, neigh.WithKernelTable(kernel),
		neigh.WithLinkMap(map[string]string{"eth0": "port", "eth1": "port"}), neigh.WithLog(zap.NewNop()))
	for _, index := range []uint32{1, 2} {
		entry, ok := table.View().Lookup(neigh.Key{Addr: addr, Ifindex: index})
		require.True(t, ok)
		require.Equal(t, index, entry.Ifindex)
		require.Equal(t, "port", entry.HardwareRoute.Device)
		require.Equal(t, byte(index), entry.HardwareRoute.DestinationMAC[5])
	}
}

// LinkList returns the fixed link list.
func (m fakeKernelTable) LinkList() ([]netlink.Link, error) {
	return m.links, nil
}

// NeighList returns the fixed neighbour list.
func (m fakeKernelTable) NeighList() ([]netlink.Neigh, error) {
	return m.neighs, nil
}

// TestNeighMonitorRejectsUnusableSourceMAC verifies that a neighbour whose
// link cannot provide a usable source MAC — a nil, all-zero, or non-EUI-48
// hardware address — is left out of the resolved nexthop cache instead of
// being admitted with a fabricated or unusable address.
func TestNeighMonitorRejectsUnusableSourceMAC(t *testing.T) {
	nexthop := netip.MustParseAddr("10.0.0.1")
	neighbourMAC := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x00, 0x01}

	tests := []struct {
		name             string
		linkHardwareAddr net.HardwareAddr
		wantPresent      bool
	}{
		{
			name:             "nil hardware address",
			linkHardwareAddr: nil,
			wantPresent:      false,
		},
		{
			name:             "all-zero hardware address",
			linkHardwareAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
			wantPresent:      false,
		},
		{
			name:             "short tunnel-style hardware address",
			linkHardwareAddr: net.HardwareAddr{0x0a, 0x00, 0x00, 0x01},
			wantPresent:      false,
		},
		{
			name:             "normal EUI-48 hardware address",
			linkHardwareAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
			wantPresent:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := neigh.NewNeighTable()
			source, err := table.CreateSource("kernel", 100, true)
			require.NoError(t, err)

			link := &netlink.Device{
				Index:        1,
				Name:         "eth0",
				HardwareAddr: tt.linkHardwareAddr,
			}
			kernelNeigh := netlink.Neigh{
				LinkIndex:    1,
				IP:           nexthop.AsSlice(),
				HardwareAddr: neighbourMAC,
				State:        netlink.NUD_REACHABLE,
			}

			fake := fakeKernelTable{
				links:  []netlink.Link{link},
				neighs: []netlink.Neigh{kernelNeigh},
			}

			neigh.NewNeighMonitor(table, source,
				neigh.WithKernelTable(fake),
				neigh.WithLog(zap.NewNop()),
			)

			entry, ok := table.View().Lookup(neigh.Key{Addr: nexthop, Ifindex: 1})
			require.Equal(t, tt.wantPresent, ok)
			if tt.wantPresent {
				require.Equal(t, [6]byte(tt.linkHardwareAddr), entry.HardwareRoute.SourceMAC)
				require.Equal(t, [6]byte(neighbourMAC), entry.HardwareRoute.DestinationMAC)
			}
		})
	}
}

// TestNeighMonitorClassifiesMissingVsMalformedDestinationMAC verifies how a
// destination hardware address is classified by its length.
//
// A neighbour with no hardware address is skipped without a warning, while a
// present but non-EUI-48 address still warns. Both are excluded from the
// resolved nexthop cache either way.
func TestNeighMonitorClassifiesMissingVsMalformedDestinationMAC(t *testing.T) {
	nexthop := netip.MustParseAddr("10.0.0.2")
	linkHardwareAddr := net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}

	tests := []struct {
		name              string
		neighHardwareAddr net.HardwareAddr
		wantWarn          bool
	}{
		{
			name:              "unresolved neighbour has no hardware address",
			neighHardwareAddr: nil,
			wantWarn:          false,
		},
		{
			name:              "malformed non-empty hardware address",
			neighHardwareAddr: net.HardwareAddr{0x0a, 0x00, 0x00, 0x01},
			wantWarn:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := neigh.NewNeighTable()
			source, err := table.CreateSource("kernel", 100, true)
			require.NoError(t, err)

			link := &netlink.Device{
				Index:        1,
				Name:         "eth0",
				HardwareAddr: linkHardwareAddr,
			}
			kernelNeigh := netlink.Neigh{
				LinkIndex:    1,
				IP:           nexthop.AsSlice(),
				HardwareAddr: tt.neighHardwareAddr,
				State:        netlink.NUD_INCOMPLETE,
			}

			fake := fakeKernelTable{
				links:  []netlink.Link{link},
				neighs: []netlink.Neigh{kernelNeigh},
			}

			core, logs := observer.New(zapcore.DebugLevel)
			neigh.NewNeighMonitor(table, source,
				neigh.WithKernelTable(fake),
				neigh.WithLog(zap.New(core)),
			)

			_, ok := table.View().Lookup(neigh.Key{Addr: nexthop, Ifindex: 1})
			require.False(t, ok, "entry with a bad destination MAC must never enter the cache")

			gotWarn := false
			for _, entry := range logs.All() {
				if entry.Level == zapcore.WarnLevel {
					gotWarn = true
				}
			}
			require.Equal(t, tt.wantWarn, gotWarn)
		})
	}
}
