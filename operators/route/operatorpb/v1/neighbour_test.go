package operatorpb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	operatorpb "github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
)

// Test_SwapNeighboursRequest_Validate verifies that source-local bindings
// require positive indices and valid device names without requiring neighbours.
func Test_SwapNeighboursRequest_Validate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request *operatorpb.SwapNeighboursRequest
		path    string
	}{
		{name: "empty observation", request: &operatorpb.SwapNeighboursRequest{Table: "publisher"}},
		{name: "MAC-less binding", request: &operatorpb.SwapNeighboursRequest{Table: "publisher", Links: map[int32]string{7: "eth0"}}},
		{name: "79 byte device", request: &operatorpb.SwapNeighboursRequest{Table: "publisher", Links: map[int32]string{7: strings.Repeat("a", 79)}}},
		{name: "negative index", request: &operatorpb.SwapNeighboursRequest{Table: "publisher", Links: map[int32]string{-1: "eth0"}}, path: "links[-1]"},
		{name: "zero index", request: &operatorpb.SwapNeighboursRequest{Table: "publisher", Links: map[int32]string{0: "eth0"}}, path: "links[0]"},
		{name: "empty device", request: &operatorpb.SwapNeighboursRequest{Table: "publisher", Links: map[int32]string{7: ""}}, path: "links[7]"},
		{name: "NUL in device", request: &operatorpb.SwapNeighboursRequest{Table: "publisher", Links: map[int32]string{7: "eth\x000"}}, path: "links[7]"},
		{name: "80 byte device", request: &operatorpb.SwapNeighboursRequest{Table: "publisher", Links: map[int32]string{7: strings.Repeat("a", 80)}}, path: "links[7]"},
		{
			name: "legacy neighbour with zero ifindex and no bindings",
			request: &operatorpb.SwapNeighboursRequest{
				Table: "publisher",
				Entries: []*operatorpb.NeighbourEntry{{
					HardwareAddr: &commonpb.MACAddress{}, LinkAddr: &commonpb.MACAddress{}, Device: "eth0",
				}},
			},
		},
		{name: "missing table", request: &operatorpb.SwapNeighboursRequest{}, path: "table"},
		{name: "invalid entry", request: &operatorpb.SwapNeighboursRequest{Table: "publisher", Entries: []*operatorpb.NeighbourEntry{nil}}, path: "entries[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.path == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.path)
			}
		})
	}
}

// Test_NeighbourEntry_Validate verifies that both MAC address fields are
// required while next-hop parsing remains the handler's responsibility.
//
// A MAC address wider than EUI-48 is rejected.
//
// A missing device is rejected.
func Test_NeighbourEntry_Validate(t *testing.T) {
	cases := []struct {
		name    string
		entry   *operatorpb.NeighbourEntry
		message string
	}{
		{
			name: "missing hardware address",
			entry: &operatorpb.NeighbourEntry{
				LinkAddr: &commonpb.MACAddress{},
			},
			message: "hardware_addr is required",
		},
		{
			name: "missing link address",
			entry: &operatorpb.NeighbourEntry{
				HardwareAddr: &commonpb.MACAddress{},
			},
			message: "link_addr is required",
		},
		{
			name: "both addresses present without next hop",
			entry: &operatorpb.NeighbourEntry{
				HardwareAddr: &commonpb.MACAddress{},
				LinkAddr:     &commonpb.MACAddress{},
				Device:       "eth0",
			},
		},
		{
			name: "broadcast addresses",
			entry: &operatorpb.NeighbourEntry{
				HardwareAddr: &commonpb.MACAddress{Addr: 0xFFFF_FFFF_FFFF},
				LinkAddr:     &commonpb.MACAddress{Addr: 0xFFFF_FFFF_FFFF},
				Device:       "eth0",
			},
		},
		{
			name: "missing device",
			entry: &operatorpb.NeighbourEntry{
				HardwareAddr: &commonpb.MACAddress{},
				LinkAddr:     &commonpb.MACAddress{},
			},
			message: "device is required",
		},
		{
			name: "hardware address wider than EUI-48",
			entry: &operatorpb.NeighbourEntry{
				HardwareAddr: &commonpb.MACAddress{Addr: 1 << 48},
				LinkAddr:     &commonpb.MACAddress{},
			},
			message: "hardware_addr must be an EUI-48 address",
		},
		{
			name: "link address wider than EUI-48",
			entry: &operatorpb.NeighbourEntry{
				HardwareAddr: &commonpb.MACAddress{},
				LinkAddr:     &commonpb.MACAddress{Addr: 1 << 48},
			},
			message: "link_addr must be an EUI-48 address",
		},
		{name: "nil entry", entry: nil, message: "hardware_addr is required"},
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

// Test_UpdateNeighboursRequest_Validate verifies that nested neighbour
// failures carry the repeated entry field path.
func Test_UpdateNeighboursRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *operatorpb.UpdateNeighboursRequest
		message string
	}{
		{name: "no entries", request: &operatorpb.UpdateNeighboursRequest{}},
		{
			name: "missing hardware address at index zero",
			request: &operatorpb.UpdateNeighboursRequest{
				Entries: []*operatorpb.NeighbourEntry{
					{LinkAddr: &commonpb.MACAddress{}},
				},
			},
			message: "entries[0]: hardware_addr is required",
		},
		{
			name: "missing link address at index one",
			request: &operatorpb.UpdateNeighboursRequest{
				Entries: []*operatorpb.NeighbourEntry{
					{
						HardwareAddr: &commonpb.MACAddress{},
						LinkAddr:     &commonpb.MACAddress{},
						Device:       "eth0",
					},
					{HardwareAddr: &commonpb.MACAddress{}},
				},
			},
			message: "entries[1]: link_addr is required",
		},
		{
			name: "all addresses present without next hops",
			request: &operatorpb.UpdateNeighboursRequest{
				Entries: []*operatorpb.NeighbourEntry{
					{
						HardwareAddr: &commonpb.MACAddress{},
						LinkAddr:     &commonpb.MACAddress{},
						Device:       "eth0",
					},
				},
			},
		},
		{name: "nil request", request: nil},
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
