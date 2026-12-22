package routepb_test

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	routepb "github.com/yanet-platform/yanet2/modules/route/controlplane/routepb/v1"
)

// validNexthop returns a complete nexthop with an empty optional counter.
func validNexthop() *routepb.FIBNexthop {
	return &routepb.FIBNexthop{
		DstMac: commonpb.NewMACAddressEUI48([6]byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x01}),
		SrcMac: commonpb.NewMACAddressEUI48([6]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}),
		Device: "eth0",
	}
}

// validRange returns a complete IPv4 range.
func validRange() *commonpb.IPRange {
	return &commonpb.IPRange{
		Start: commonpb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.0")),
		End:   commonpb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.255")),
	}
}

// Test_DeleteConfigRequest_Validate verifies that deletion requires a name
// and preserves the named-request and nil-receiver validation contract.
func Test_DeleteConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *routepb.DeleteConfigRequest
		message string
	}{
		{name: "empty name", request: &routepb.DeleteConfigRequest{}, message: "name is required"},
		{name: "named request", request: &routepb.DeleteConfigRequest{Name: "route0"}},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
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
		request *routepb.ShowFIBRequest
		message string
	}{
		{name: "empty name", request: &routepb.ShowFIBRequest{}, message: "name is required"},
		{name: "named request", request: &routepb.ShowFIBRequest{Name: "route0"}},
		{name: "IPv4 only", request: &routepb.ShowFIBRequest{Name: "route0", Ipv4Only: true}},
		{name: "IPv6 only", request: &routepb.ShowFIBRequest{Name: "route0", Ipv6Only: true}},
		{
			name:    "both family filters",
			request: &routepb.ShowFIBRequest{Name: "route0", Ipv4Only: true, Ipv6Only: true},
			message: "ipv4_only and ipv6_only must not both be set",
		},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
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
	host := &routepb.FIBHost{Address: validRange().GetStart(), Nexthop: validNexthop()}
	cases := []struct {
		name    string
		request *routepb.UpdateFIBRequest
		message string
	}{
		{
			name:    "empty module name",
			request: &routepb.UpdateFIBRequest{},
			message: "module_name is required",
		},
		{
			name: "invalid nested nexthop",
			request: &routepb.UpdateFIBRequest{
				ModuleName: "route0",
				Entries: []*routepb.FIBEntry{{
					Range: validRange(),
					Nexthops: []*routepb.FIBNexthop{{
						DstMac: commonpb.NewMACAddressEUI48([6]byte{}),
						Device: "eth0",
					}},
				}},
			},
			message: "entries[0]: nexthops[0]: src_mac is required",
		},
		{
			name: "nil entry at repeated index",
			request: &routepb.UpdateFIBRequest{
				ModuleName: "route0",
				Entries:    []*routepb.FIBEntry{nil},
			},
			message: "entries[0] is required",
		},
		{
			name: "entry without range at repeated index",
			request: &routepb.UpdateFIBRequest{
				ModuleName: "route0",
				Entries:    []*routepb.FIBEntry{{Range: validRange()}, {}},
			},
			message: "entries[1]: range is required",
		},
		{
			name: "valid request",
			request: &routepb.UpdateFIBRequest{
				ModuleName: "route0",
				Entries: []*routepb.FIBEntry{{
					Range:    validRange(),
					Nexthops: []*routepb.FIBNexthop{validNexthop()},
				}},
			},
		},
		{
			name:    "nil host at repeated index",
			request: &routepb.UpdateFIBRequest{ModuleName: "route0", Hosts: []*routepb.FIBHost{host, nil}},
			message: "hosts[1] is required",
		},
		{
			name:    "invalid host at repeated index",
			request: &routepb.UpdateFIBRequest{ModuleName: "route0", Hosts: []*routepb.FIBHost{host, {}}},
			message: "hosts[1]: address is required",
		},
		{
			name:    "valid request with hosts",
			request: &routepb.UpdateFIBRequest{ModuleName: "route0", Hosts: []*routepb.FIBHost{host}},
		},
		{name: "nil request", request: nil, message: "module_name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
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
	address := validRange().GetStart()
	ipv6 := commonpb.NewIPAddressFromAddr(netip.MustParseAddr("2001:db8::7"))
	counted, invalid := validNexthop(), validNexthop()
	counted.Counter = "nexthop_host"
	invalid.Device = ""

	for _, tc := range []struct {
		name    string
		address *commonpb.IPAddress
		nexthop *routepb.FIBNexthop
		message string
	}{
		{"IPv4 host", address, validNexthop(), ""},
		{"IPv6 host", ipv6, validNexthop(), ""},
		{"missing address", nil, validNexthop(), "address is required"},
		{"short address", &commonpb.IPAddress{Addr: []byte{10, 0, 0}}, validNexthop(), "address must be 4 or 16 bytes"},
		{"missing nexthop", address, nil, "nexthop is required"},
		{"invalid nexthop", address, invalid, "nexthop: device is required"},
		{"dedicated counter", address, counted, "nexthop.counter must be empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &routepb.FIBHost{Address: tc.address, Nexthop: tc.nexthop}
			err := host.Validate()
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
		entry   *routepb.FIBEntry
		message string
	}{
		{name: "nil entry", entry: nil, message: "range is required"},
		{name: "missing range", entry: &routepb.FIBEntry{}, message: "range is required"},
		{
			name: "missing range start",
			entry: &routepb.FIBEntry{
				Range: &commonpb.IPRange{End: validRange().GetEnd()},
			},
			message: "range.start is required",
		},
		{
			name: "missing range end",
			entry: &routepb.FIBEntry{
				Range: &commonpb.IPRange{Start: validRange().GetStart()},
			},
			message: "range.end is required",
		},
		{name: "entry without nexthops", entry: &routepb.FIBEntry{Range: validRange()}},
		{
			name: "nil nexthop at repeated index",
			entry: &routepb.FIBEntry{
				Range:    validRange(),
				Nexthops: []*routepb.FIBNexthop{validNexthop(), nil},
			},
			message: "nexthops[1]: src_mac is required",
		},
		{
			name: "valid entry",
			entry: &routepb.FIBEntry{
				Range:    validRange(),
				Nexthops: []*routepb.FIBNexthop{validNexthop()},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.entry.Validate()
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
		nexthop *routepb.FIBNexthop
		message string
	}{
		{name: "nil nexthop", nexthop: nil, message: "src_mac is required"},
		{
			name: "missing source MAC",
			nexthop: &routepb.FIBNexthop{
				DstMac: commonpb.NewMACAddressEUI48([6]byte{}),
				Device: "eth0",
			},
			message: "src_mac is required",
		},
		{
			name: "missing destination MAC",
			nexthop: &routepb.FIBNexthop{
				SrcMac: commonpb.NewMACAddressEUI48([6]byte{}),
				Device: "eth0",
			},
			message: "dst_mac is required",
		},
		{
			name: "broadcast MACs",
			nexthop: func() *routepb.FIBNexthop {
				result := validNexthop()
				result.SrcMac = &commonpb.MACAddress{Addr: 0xFFFF_FFFF_FFFF}
				result.DstMac = &commonpb.MACAddress{Addr: 0xFFFF_FFFF_FFFF}
				return result
			}(),
		},
		{
			name: "source MAC wider than EUI-48",
			nexthop: func() *routepb.FIBNexthop {
				result := validNexthop()
				result.SrcMac = &commonpb.MACAddress{Addr: 1 << 48}
				return result
			}(),
			message: "src_mac must be an EUI-48 address",
		},
		{
			name: "destination MAC wider than EUI-48",
			nexthop: func() *routepb.FIBNexthop {
				result := validNexthop()
				result.DstMac = &commonpb.MACAddress{Addr: 1 << 48}
				return result
			}(),
			message: "dst_mac must be an EUI-48 address",
		},
		{
			name:    "missing device",
			nexthop: &routepb.FIBNexthop{SrcMac: commonpb.NewMACAddressEUI48([6]byte{}), DstMac: commonpb.NewMACAddressEUI48([6]byte{})},
			message: "device is required",
		},
		{
			name:    "device contains NUL",
			nexthop: func() *routepb.FIBNexthop { result := validNexthop(); result.Device = "eth\x00backup"; return result }(),
			message: "device must not contain NUL",
		},
		{
			name: "device reaches buffer limit",
			nexthop: func() *routepb.FIBNexthop {
				result := validNexthop()
				result.Device = strings.Repeat("d", commonpb.MaxDeviceNameLen)
				return result
			}(),
			message: "device must be shorter than 80 bytes",
		},
		{
			name: "device at usable limit",
			nexthop: func() *routepb.FIBNexthop {
				result := validNexthop()
				result.Device = strings.Repeat("d", commonpb.MaxDeviceNameLen-1)
				return result
			}(),
		},
		{name: "empty counter", nexthop: validNexthop()},
		{
			name: "counter misses prefix",
			nexthop: func() *routepb.FIBNexthop {
				result := validNexthop()
				result.Counter = "route_forwarded_v4"
				return result
			}(),
			message: `counter must start with "nexthop_"`,
		},
		{
			name: "counter contains NUL",
			nexthop: func() *routepb.FIBNexthop {
				result := validNexthop()
				result.Counter = counterPrefix + "ab\x00cd"
				return result
			}(),
			message: "counter must not contain NUL",
		},
		{
			name: "counter at usable limit",
			nexthop: func() *routepb.FIBNexthop {
				result := validNexthop()
				result.Counter = counterPrefix + strings.Repeat("c", routepb.MaxCounterNameLen-len(counterPrefix))
				return result
			}(),
		},
		{
			name: "counter reaches buffer limit",
			nexthop: func() *routepb.FIBNexthop {
				result := validNexthop()
				result.Counter = counterPrefix + strings.Repeat("c", routepb.MaxCounterNameLen+1-len(counterPrefix))
				return result
			}(),
			message: "counter must be shorter than 128 bytes",
		},
		{
			name: "valid explicit counter",
			nexthop: func() *routepb.FIBNexthop {
				result := validNexthop()
				result.Counter = counterPrefix + "packets"
				return result
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.nexthop.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
