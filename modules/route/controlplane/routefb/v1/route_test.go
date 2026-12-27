package routefb_test

import (
	"net/netip"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/hwroute"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
)

// validNexthop returns a complete nexthop with an empty optional counter.
func validNexthop() *routefb.FIBNexthopT {
	return &routefb.FIBNexthopT{
		DstMac: commonfb.NewMACAddressEUI48([6]byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x01}),
		SrcMac: commonfb.NewMACAddressEUI48([6]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}),
		Device: "eth0",
	}
}

// validRange returns a complete IPv4 range.
func validRange() *commonfb.IPRangeT {
	return &commonfb.IPRangeT{
		Start: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.0")),
		End:   commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.255")),
	}
}

// Test_DeleteConfigRequest_Validate verifies that deletion requires a name
// and preserves the named-request and nil-receiver validation contract.
func Test_DeleteConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *routefb.DeleteConfigRequestT
		message string
	}{
		{name: "empty name", request: &routefb.DeleteConfigRequestT{}, message: "name is required"},
		{name: "named request", request: &routefb.DeleteConfigRequestT{Name: "route0"}},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			var view *routefb.DeleteConfigRequest
			if tc.request != nil {
				builder.Finish(tc.request.Pack(builder))
				view = routefb.GetRootAsDeleteConfigRequest(builder.FinishedBytes(), 0)
			}
			err := view.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_ShowFIBRequest_Validate verifies that FIB inspection requires a
// configuration name while a named request passes unchanged.
//
// Both family filters together are rejected.
func Test_ShowFIBRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *routefb.ShowFIBRequestT
		message string
	}{
		{name: "empty name", request: &routefb.ShowFIBRequestT{}, message: "name is required"},
		{name: "named request", request: &routefb.ShowFIBRequestT{Name: "route0"}},
		{name: "IPv4 only", request: &routefb.ShowFIBRequestT{Name: "route0", Ipv4Only: true}},
		{name: "IPv6 only", request: &routefb.ShowFIBRequestT{Name: "route0", Ipv6Only: true}},
		{
			name:    "both family filters",
			request: &routefb.ShowFIBRequestT{Name: "route0", Ipv4Only: true, Ipv6Only: true},
			message: "ipv4_only and ipv6_only must not both be set",
		},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			var view *routefb.ShowFIBRequest
			if tc.request != nil {
				builder.Finish(tc.request.Pack(builder))
				view = routefb.GetRootAsShowFIBRequest(builder.FinishedBytes(), 0)
			}
			err := view.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_UpdateFIBRequest_Validate verifies that module names and nested FIB
// entries are validated with their repeated field paths.
func Test_UpdateFIBRequest_Validate(t *testing.T) {
	host := &routefb.FIBHostT{Address: validRange().Start, Nexthop: validNexthop()}
	cases := []struct {
		name    string
		request *routefb.UpdateFIBRequestT
		message string
	}{
		{
			name:    "empty module name",
			request: &routefb.UpdateFIBRequestT{},
			message: "module_name is required",
		},
		{
			name: "invalid nested nexthop",
			request: &routefb.UpdateFIBRequestT{
				ModuleName: "route0",
				Entries: []*routefb.FIBEntryT{{
					Range: validRange(),
					Nexthops: []*routefb.FIBNexthopT{{
						DstMac: commonfb.NewMACAddressEUI48([6]byte{}),
						Device: "eth0",
					}},
				}},
			},
			message: "entries[0]: nexthops[0]: src_mac is required",
		},
		{
			name: "entry without range at repeated index",
			request: &routefb.UpdateFIBRequestT{
				ModuleName: "route0",
				Entries:    []*routefb.FIBEntryT{{Range: validRange()}, {}},
			},
			message: "entries[1]: range is required",
		},
		{
			name: "valid request",
			request: &routefb.UpdateFIBRequestT{
				ModuleName: "route0",
				Entries: []*routefb.FIBEntryT{{
					Range:    validRange(),
					Nexthops: []*routefb.FIBNexthopT{validNexthop()},
				}},
			},
		},
		{
			name:    "invalid host at repeated index",
			request: &routefb.UpdateFIBRequestT{ModuleName: "route0", Hosts: []*routefb.FIBHostT{host, {}}},
			message: "hosts[1]: address is required",
		},
		{
			name:    "valid request with hosts",
			request: &routefb.UpdateFIBRequestT{ModuleName: "route0", Hosts: []*routefb.FIBHostT{host}},
		},
		{name: "nil request", request: nil, message: "module_name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			var view *routefb.UpdateFIBRequest
			if tc.request != nil {
				builder.Finish(tc.request.Pack(builder))
				view = routefb.GetRootAsUpdateFIBRequest(builder.FinishedBytes(), 0)
			}
			err := view.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_FIBHost_Validate verifies that a host needs a full address
// and a valid nexthop without a dedicated counter.
func Test_FIBHost_Validate(t *testing.T) {
	address := validRange().Start
	ipv6 := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("2001:db8::7"))
	counted, invalid := validNexthop(), validNexthop()
	counted.Counter = "nexthop_host"
	invalid.Device = ""

	for _, tc := range []struct {
		name    string
		address *commonfb.IPAddressT
		nexthop *routefb.FIBNexthopT
		message string
	}{
		{"IPv4 host", address, validNexthop(), ""},
		{"IPv6 host", ipv6, validNexthop(), ""},
		{"missing address", nil, validNexthop(), "address is required"},
		{"short address", &commonfb.IPAddressT{Addr: []byte{10, 0, 0}}, validNexthop(), "invalid IP address length"},
		{"missing nexthop", address, nil, "nexthop is required"},
		{"invalid nexthop", address, invalid, "nexthop: device is required"},
		{"dedicated counter", address, counted, "nexthop.counter must be empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &routefb.FIBHostT{Address: tc.address, Nexthop: tc.nexthop}
			builder := flatbuffers.NewBuilder(0)
			builder.Finish(host.Pack(builder))
			view := routefb.GetRootAsFIBHost(builder.FinishedBytes(), 0)
			err := view.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.message)
			}
		})
	}
}

// Test_FIBEntry_Validate verifies that the range and its bounds are required,
// nexthop errors retain their repeated field index and valid entries pass.
func Test_FIBEntry_Validate(t *testing.T) {
	cases := []struct {
		name    string
		entry   *routefb.FIBEntryT
		message string
	}{
		{name: "nil entry", entry: nil, message: "range is required"},
		{name: "missing range", entry: &routefb.FIBEntryT{}, message: "range is required"},
		{
			name: "missing range start",
			entry: &routefb.FIBEntryT{
				Range: &commonfb.IPRangeT{End: validRange().End},
			},
			message: "range.start is required",
		},
		{
			name: "missing range end",
			entry: &routefb.FIBEntryT{
				Range: &commonfb.IPRangeT{Start: validRange().Start},
			},
			message: "range.end is required",
		},
		{name: "entry without nexthops", entry: &routefb.FIBEntryT{Range: validRange()}},
		{
			name: "valid entry",
			entry: &routefb.FIBEntryT{
				Range:    validRange(),
				Nexthops: []*routefb.FIBNexthopT{validNexthop()},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			var view *routefb.FIBEntry
			if tc.entry != nil {
				builder.Finish(tc.entry.Pack(builder))
				view = routefb.GetRootAsFIBEntry(builder.FinishedBytes(), 0)
			}
			err := view.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_FIBNexthop_Validate verifies that required fields and C-bound device
// and explicit counter rules are reported with the field that failed.
//
// A MAC address wider than EUI-48 is rejected.
func Test_FIBNexthop_Validate(t *testing.T) {
	counterPrefix := "nexthop_"

	cases := []struct {
		name    string
		nexthop *routefb.FIBNexthopT
		message string
	}{
		{name: "nil nexthop", nexthop: nil, message: "src_mac is required"},
		{
			name: "missing source MAC",
			nexthop: &routefb.FIBNexthopT{
				DstMac: commonfb.NewMACAddressEUI48([6]byte{}),
				Device: "eth0",
			},
			message: "src_mac is required",
		},
		{
			name: "missing destination MAC",
			nexthop: &routefb.FIBNexthopT{
				SrcMac: commonfb.NewMACAddressEUI48([6]byte{}),
				Device: "eth0",
			},
			message: "dst_mac is required",
		},
		{
			name: "broadcast MACs",
			nexthop: func() *routefb.FIBNexthopT {
				result := validNexthop()
				result.SrcMac = &commonfb.MACAddressT{Addr: 0xFFFF_FFFF_FFFF}
				result.DstMac = &commonfb.MACAddressT{Addr: 0xFFFF_FFFF_FFFF}
				return result
			}(),
		},
		{
			name: "source MAC wider than EUI-48",
			nexthop: func() *routefb.FIBNexthopT {
				result := validNexthop()
				result.SrcMac = &commonfb.MACAddressT{Addr: 1 << 48}
				return result
			}(),
			message: "src_mac must be an EUI-48 address",
		},
		{
			name: "destination MAC wider than EUI-48",
			nexthop: func() *routefb.FIBNexthopT {
				result := validNexthop()
				result.DstMac = &commonfb.MACAddressT{Addr: 1 << 48}
				return result
			}(),
			message: "dst_mac must be an EUI-48 address",
		},
		{
			name:    "missing device",
			nexthop: &routefb.FIBNexthopT{SrcMac: commonfb.NewMACAddressEUI48([6]byte{}), DstMac: commonfb.NewMACAddressEUI48([6]byte{})},
			message: "device is required",
		},
		{
			name:    "device contains NUL",
			nexthop: func() *routefb.FIBNexthopT { result := validNexthop(); result.Device = "eth\x00backup"; return result }(),
			message: "device must not contain NUL",
		},
		{
			name: "device reaches buffer limit",
			nexthop: func() *routefb.FIBNexthopT {
				result := validNexthop()
				result.Device = strings.Repeat("d", commonfb.MaxDeviceNameLen)
				return result
			}(),
			message: "device must be shorter than 80 bytes",
		},
		{
			name: "device at usable limit",
			nexthop: func() *routefb.FIBNexthopT {
				result := validNexthop()
				result.Device = strings.Repeat("d", commonfb.MaxDeviceNameLen-1)
				return result
			}(),
		},
		{name: "empty counter", nexthop: validNexthop()},
		{
			name: "counter misses prefix",
			nexthop: func() *routefb.FIBNexthopT {
				result := validNexthop()
				result.Counter = "route_forwarded_v4"
				return result
			}(),
			message: `counter must start with "nexthop_"`,
		},
		{
			name: "counter contains NUL",
			nexthop: func() *routefb.FIBNexthopT {
				result := validNexthop()
				result.Counter = counterPrefix + "ab\x00cd"
				return result
			}(),
			message: "counter must not contain NUL",
		},
		{
			name: "counter at usable limit",
			nexthop: func() *routefb.FIBNexthopT {
				result := validNexthop()
				result.Counter = counterPrefix + strings.Repeat("c", commonfb.MaxCounterNameLen-1-len(counterPrefix))
				return result
			}(),
		},
		{
			name: "counter reaches buffer limit",
			nexthop: func() *routefb.FIBNexthopT {
				result := validNexthop()
				result.Counter = counterPrefix + strings.Repeat("c", commonfb.MaxCounterNameLen-len(counterPrefix))
				return result
			}(),
			message: "counter must be shorter than 128 bytes",
		},
		{
			name: "valid explicit counter",
			nexthop: func() *routefb.FIBNexthopT {
				result := validNexthop()
				result.Counter = counterPrefix + "packets"
				return result
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			var view *routefb.FIBNexthop
			if tc.nexthop != nil {
				builder.Finish(tc.nexthop.Pack(builder))
				view = routefb.GetRootAsFIBNexthop(builder.FinishedBytes(), 0)
			}
			err := view.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_FIBBuilder_Reuse verifies that finishing a table discards all
// offsets and keeps the previous message intact during the next build.
func Test_FIBBuilder_Reuse(t *testing.T) {
	builder := routefb.NewFIBBuilder(1, 1)
	hop := hwroute.HardwareRoute{Device: "port0"}
	ipv4 := netip.MustParseAddr("192.0.2.1")
	ipv6 := netip.MustParseAddr("2001:db8::1")

	builder.AddNexthop(hop, "nexthop_shared")
	require.NoError(t, builder.AddEntry(ipv4, ipv4))
	builder.AddHost(ipv6, hop)
	builder.AddNexthop(hop, "nexthop_pending")
	update := builder.FinishUpdate("first")

	builder.AddNexthop(hop, "nexthop_shared")
	require.NoError(t, builder.AddEntry(ipv6, ipv6))
	show := builder.FinishShow("second")
	empty := fbtest.Receive(builder.FinishUpdate("empty"))
	require.Zero(t, empty.EntriesLength())
	require.Zero(t, empty.HostsLength())

	second := fbtest.Receive(show)
	require.Equal(t, "second", string(second.ModuleName()))
	require.Zero(t, second.HostsLength())
	require.Equal(t, 1, second.EntriesLength())
	var entry routefb.FIBEntry
	require.True(t, second.Entries(&entry, 0))
	require.Equal(t, 1, entry.NexthopsLength())
	var member routefb.FIBNexthop
	require.True(t, entry.Nexthops(&member, 0))
	require.Equal(t, "port0", string(member.Device()))
	require.Equal(t, "nexthop_shared", string(member.Counter()))
	start, _, err := entry.Range(nil).ToRange()
	require.NoError(t, err)
	require.Equal(t, ipv6, start)

	first := fbtest.Receive(update)
	require.Equal(t, "first", string(first.ModuleName()))
	require.Equal(t, 1, first.EntriesLength())
	require.Equal(t, 1, first.HostsLength())
	require.True(t, first.Entries(&entry, 0))
	start, _, err = entry.Range(nil).ToRange()
	require.NoError(t, err)
	require.Equal(t, ipv4, start)
}
