package operatorfb_test

import (
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

// Test_NeighbourEntry_Validate verifies that both MAC address fields are
// required while next-hop parsing remains the handler's responsibility.
//
// Both addresses must fit EUI-48 and the device name is mandatory.
func Test_NeighbourEntry_Validate(t *testing.T) {
	cases := []struct {
		name    string
		entry   *operatorfb.NeighbourEntryT
		message string
	}{
		{
			name: "missing hardware address",
			entry: &operatorfb.NeighbourEntryT{
				LinkAddr: &commonfb.MACAddressT{},
			},
			message: "hardware_addr is required",
		},
		{
			name: "missing link address",
			entry: &operatorfb.NeighbourEntryT{
				HardwareAddr: &commonfb.MACAddressT{},
			},
			message: "link_addr is required",
		},
		{
			name: "both addresses present without next hop",
			entry: &operatorfb.NeighbourEntryT{
				HardwareAddr: &commonfb.MACAddressT{},
				LinkAddr:     &commonfb.MACAddressT{},
				Device:       "eth0",
			},
		},
		{
			name: "broadcast addresses",
			entry: &operatorfb.NeighbourEntryT{
				HardwareAddr: &commonfb.MACAddressT{Addr: 0xFFFF_FFFF_FFFF},
				LinkAddr:     &commonfb.MACAddressT{Addr: 0xFFFF_FFFF_FFFF},
				Device:       "eth0",
			},
		},
		{
			name: "missing device",
			entry: &operatorfb.NeighbourEntryT{
				HardwareAddr: &commonfb.MACAddressT{},
				LinkAddr:     &commonfb.MACAddressT{},
			},
			message: "device is required",
		},
		{
			name: "hardware address wider than EUI-48",
			entry: &operatorfb.NeighbourEntryT{
				HardwareAddr: &commonfb.MACAddressT{Addr: 1 << 48},
				LinkAddr:     &commonfb.MACAddressT{},
			},
			message: "hardware_addr must be an EUI-48 address",
		},
		{
			name: "link address wider than EUI-48",
			entry: &operatorfb.NeighbourEntryT{
				HardwareAddr: &commonfb.MACAddressT{},
				LinkAddr:     &commonfb.MACAddressT{Addr: 1 << 48},
			},
			message: "link_addr must be an EUI-48 address",
		},
		{name: "nil entry", entry: nil, message: "hardware_addr is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var entry *operatorfb.NeighbourEntry
			if tc.entry != nil {
				builder := flatbuffers.NewBuilder(0)
				builder.Finish(tc.entry.Pack(builder))
				entry = operatorfb.GetRootAsNeighbourEntry(builder.FinishedBytes(), 0)
			}
			err := entry.Validate()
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
		request *operatorfb.UpdateNeighboursRequestT
		message string
	}{
		{name: "no entries", request: &operatorfb.UpdateNeighboursRequestT{}},
		{
			name: "missing hardware address at index zero",
			request: &operatorfb.UpdateNeighboursRequestT{
				Entries: []*operatorfb.NeighbourEntryT{
					{LinkAddr: &commonfb.MACAddressT{}},
				},
			},
			message: "entries[0]: hardware_addr is required",
		},
		{
			name: "missing link address at index one",
			request: &operatorfb.UpdateNeighboursRequestT{
				Entries: []*operatorfb.NeighbourEntryT{
					{
						HardwareAddr: &commonfb.MACAddressT{},
						LinkAddr:     &commonfb.MACAddressT{},
						Device:       "eth0",
					},
					{HardwareAddr: &commonfb.MACAddressT{}},
				},
			},
			message: "entries[1]: link_addr is required",
		},
		{
			name: "all addresses present without next hops",
			request: &operatorfb.UpdateNeighboursRequestT{
				Entries: []*operatorfb.NeighbourEntryT{
					{
						HardwareAddr: &commonfb.MACAddressT{},
						LinkAddr:     &commonfb.MACAddressT{},
						Device:       "eth0",
					},
				},
			},
		},
		{name: "nil request", request: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var request *operatorfb.UpdateNeighboursRequest
			if tc.request != nil {
				builder := flatbuffers.NewBuilder(0)
				builder.Finish(tc.request.Pack(builder))
				request = operatorfb.GetRootAsUpdateNeighboursRequest(builder.FinishedBytes(), 0)
			}
			err := request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
