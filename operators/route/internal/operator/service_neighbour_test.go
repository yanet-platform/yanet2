package operator_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/operator"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	"github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
)

// Test_NeighbourService_ScopedRemoval verifies that an ambiguous legacy batch
// preserves the entire snapshot and exact deletion leaves the other link.
func Test_NeighbourService_ScopedRemoval(t *testing.T) {
	service, _ := newNeighbourFixture(t)
	first := entryRequest("fe80::2", [6]byte{2, 0, 0, 0, 0, 1}, "vx1").Entries[0]
	second := entryRequest("fe80::2", [6]byte{2, 0, 0, 0, 0, 2}, "vx2").Entries[0]
	other := entryRequest("192.0.2.1", [6]byte{2, 0, 0, 0, 0, 3}, "vx3").Entries[0]
	first.Ifindex, second.Ifindex = 101, 102
	_, err := service.SwapNeighbours(t.Context(), &operatorpb.SwapNeighboursRequest{
		Table: "static", Entries: []*operatorpb.NeighbourEntry{first, second, other},
	})
	require.NoError(t, err)
	legacy := &operatorpb.RemoveNeighboursRequest{NextHops: []*commonpb.IPAddress{other.NextHop, first.NextHop}}
	_, err = service.RemoveNeighbours(t.Context(), legacy)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	list, err := service.List(t.Context(), &operatorpb.ListNeighboursRequest{})
	require.NoError(t, err)
	require.Len(t, list.Neighbours, 3)
	legacy.Keys = []*operatorpb.NeighbourKey{{NextHop: first.NextHop, Ifindex: 101}}
	_, err = service.RemoveNeighbours(t.Context(), legacy)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	legacy.NextHops = nil
	_, err = service.RemoveNeighbours(t.Context(), legacy)
	require.NoError(t, err)
	list, err = service.List(t.Context(), &operatorpb.ListNeighboursRequest{})
	require.NoError(t, err)
	require.Len(t, list.Neighbours, 2)
	require.ElementsMatch(t, []uint32{0, 102}, []uint32{list.Neighbours[0].Ifindex, list.Neighbours[1].Ifindex})
	_, err = service.SwapNeighbours(t.Context(), &operatorpb.SwapNeighboursRequest{Table: "static"})
	require.NoError(t, err)
	list, err = service.List(t.Context(), &operatorpb.ListNeighboursRequest{})
	require.NoError(t, err)
	require.Empty(t, list.Neighbours)
}

func Test_NeighbourService_MixedInterfaceRemoval(t *testing.T) {
	service, _ := newNeighbourFixture(t)
	for _, address := range []string{"fe80::2", "fe80::3"} {
		for _, index := range []uint32{101, 102} {
			request := entryRequest(address, [6]byte{2, 0, 0, 0, 0, byte(index)}, "port")
			request.Entries[0].Ifindex = index
			_, err := service.UpdateNeighbours(t.Context(), request)
			require.NoError(t, err)
		}
	}
	first := netip.MustParseAddr("fe80::2")
	second := netip.MustParseAddr("fe80::3")
	_, err := service.RemoveNeighbours(t.Context(), &operatorpb.RemoveNeighboursRequest{
		Keys: []*operatorpb.NeighbourKey{
			{NextHop: commonpb.NewIPAddressFromAddr(first), Ifindex: 101},
			{NextHop: commonpb.NewIPAddressFromAddr(second), Ifindex: 102},
		},
	})
	require.NoError(t, err)
	list, err := service.List(t.Context(), &operatorpb.ListNeighboursRequest{})
	require.NoError(t, err)
	require.Len(t, list.Neighbours, 2)
	remaining := map[netip.Addr]uint32{}
	for _, entry := range list.Neighbours {
		address, err := entry.NextHop.ToAddr()
		require.NoError(t, err)
		remaining[address] = entry.Ifindex
	}
	require.Equal(t, map[netip.Addr]uint32{first: 102, second: 101}, remaining)
}

// Test_NeighbourService_ScopedUpdates verifies that editing a scoped neighbour
// and deleting the unscoped key preserve the other interface.
func Test_NeighbourService_ScopedUpdates(t *testing.T) {
	service, _ := newNeighbourFixture(t)
	for _, index := range []uint32{0, 101, 102} {
		req := entryRequest("fe80::2", [6]byte{2, 0, 0, 0, 0, byte(index)}, "port")
		req.Entries[0].Ifindex = index
		_, err := service.UpdateNeighbours(t.Context(), req)
		require.NoError(t, err)
	}
	edit := entryRequest("fe80::2", [6]byte{2, 0, 0, 0, 0, 42}, "port")
	edit.Entries[0].Ifindex = 101
	_, err := service.UpdateNeighbours(t.Context(), edit)
	require.NoError(t, err)
	hop := edit.Entries[0].NextHop
	before, err := service.List(t.Context(), &operatorpb.ListNeighboursRequest{})
	require.NoError(t, err)
	require.Len(t, before.Neighbours, 3)
	_, err = service.RemoveNeighbours(t.Context(), &operatorpb.RemoveNeighboursRequest{
		Keys: []*operatorpb.NeighbourKey{{NextHop: hop}},
	})
	require.NoError(t, err)
	list, err := service.List(t.Context(), &operatorpb.ListNeighboursRequest{})
	require.NoError(t, err)
	got := map[uint32]byte{}
	for _, entry := range list.Neighbours {
		got[entry.Ifindex] = entry.LinkAddr.EUI48()[5]
	}
	require.Equal(t, map[uint32]byte{101: 42, 102: 102}, got)
}

// newNeighbourFixture returns a neighbour service over a table whose change
// hook increments the returned counter.
func newNeighbourFixture(t *testing.T) (*operator.NeighbourService, *int) {
	t.Helper()

	fired := 0
	table := neigh.NewNeighTable(neigh.WithTableOnChanged(func() { fired++ }))
	_, err := table.CreateSource("static", 10, true)
	require.NoError(t, err)

	return operator.NewNeighbourService(table), &fired
}

// entryRequest builds an update request for one permanent neighbour.
func entryRequest(nexthop string, destinationMAC [6]byte, device string) *operatorpb.UpdateNeighboursRequest {
	return &operatorpb.UpdateNeighboursRequest{
		Entries: []*operatorpb.NeighbourEntry{{
			NextHop:      commonpb.NewIPAddressFromAddr(netip.MustParseAddr(nexthop)),
			LinkAddr:     commonpb.NewMACAddressEUI48(destinationMAC),
			HardwareAddr: commonpb.NewMACAddressEUI48([6]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}),
			Device:       device,
		}},
	}
}

// Test_NeighbourService_UpdateNeighbours_WakesOnlyOnHardwareRouteChange
// verifies that a neighbour configured over the wire reaches the reconcile
// loop only when it changes a hardware route.
func Test_NeighbourService_UpdateNeighbours_WakesOnlyOnHardwareRouteChange(t *testing.T) {
	service, fired := newNeighbourFixture(t)
	mac := [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}

	_, err := service.UpdateNeighbours(t.Context(), entryRequest("10.0.0.1", mac, "eth0"))
	require.NoError(t, err)
	require.Equal(t, 1, *fired, "a newly configured neighbour must reach the reconcile loop")

	_, err = service.UpdateNeighbours(t.Context(), entryRequest("10.0.0.1", mac, "eth0"))
	require.NoError(t, err)
	require.Equal(t, 1, *fired, "re-sending an unchanged neighbour must not reach the reconcile loop")

	changed := [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0x00}
	_, err = service.UpdateNeighbours(t.Context(), entryRequest("10.0.0.1", changed, "eth0"))
	require.NoError(t, err)
	require.Equal(t, 2, *fired, "a changed destination address must reach the reconcile loop")
}

// Test_NeighbourService_RemoveNeighbours_WakesOnlyWhenAnEntryGoesAway
// verifies that only a withdrawal that removes a nexthop reaches the loop.
func Test_NeighbourService_RemoveNeighbours_WakesOnlyWhenAnEntryGoesAway(t *testing.T) {
	service, fired := newNeighbourFixture(t)

	_, err := service.UpdateNeighbours(t.Context(), entryRequest("10.0.0.1", [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}, "eth0"))
	require.NoError(t, err)
	require.Equal(t, 1, *fired)

	unknown := commonpb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.2"))
	_, err = service.RemoveNeighbours(t.Context(), &operatorpb.RemoveNeighboursRequest{
		NextHops: []*commonpb.IPAddress{unknown},
	})
	require.NoError(t, err)
	require.Equal(t, 1, *fired, "withdrawing an unknown neighbour must not reach the reconcile loop")

	known := commonpb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.1"))
	_, err = service.RemoveNeighbours(t.Context(), &operatorpb.RemoveNeighboursRequest{
		NextHops: []*commonpb.IPAddress{known},
	})
	require.NoError(t, err)
	require.Equal(t, 2, *fired, "withdrawing a configured neighbour must reach the reconcile loop")
}

// Test_NeighbourService_TableErrorCodes verifies that each refusal of the
// neighbour table reaches the client with its own status code.
func Test_NeighbourService_TableErrorCodes(t *testing.T) {
	cases := []struct {
		name string
		call func(t *testing.T, service *operator.NeighbourService) error
		code codes.Code
	}{
		{
			name: "create an existing table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				_, err := service.CreateTable(t.Context(), &operatorpb.CreateNeighbourTableRequest{Name: "static"})
				return err
			},
			code: codes.AlreadyExists,
		},
		{
			name: "update a missing table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				_, err := service.UpdateTable(t.Context(), &operatorpb.UpdateNeighbourTableRequest{Name: "missing"})
				return err
			},
			code: codes.NotFound,
		},
		{
			name: "remove a missing table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				_, err := service.RemoveTable(t.Context(), &operatorpb.RemoveNeighbourTableRequest{Name: "missing"})
				return err
			},
			code: codes.NotFound,
		},
		{
			name: "remove a built-in table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				_, err := service.RemoveTable(t.Context(), &operatorpb.RemoveNeighbourTableRequest{Name: "static"})
				return err
			},
			code: codes.FailedPrecondition,
		},
		{
			name: "update neighbours of a missing table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				request := entryRequest("10.0.0.1", [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}, "eth0")
				request.Table = "missing"
				_, err := service.UpdateNeighbours(t.Context(), request)
				return err
			},
			code: codes.NotFound,
		},
		{
			name: "remove neighbours of a missing table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				_, err := service.RemoveNeighbours(t.Context(), &operatorpb.RemoveNeighboursRequest{
					Table:    "missing",
					NextHops: []*commonpb.IPAddress{commonpb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.1"))},
				})
				return err
			},
			code: codes.NotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service, _ := newNeighbourFixture(t)

			err := tc.call(t, service)
			require.Equal(t, tc.code, status.Code(err))
		})
	}
}
