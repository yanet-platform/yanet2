package operator_test

import (
	"net/netip"
	"testing"
	"testing/synctest"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/operators/route/internal/operator"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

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

// packNeighbourRequest freezes a fixture for direct or gRPC delivery.
func packNeighbourRequest[Root any](message interface {
	Pack(*flatbuffers.Builder) flatbuffers.UOffsetT
}) *xgrpc.FlatBuffer[Root] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish(message.Pack(builder))
	return xgrpc.TakeFlatBuffer[Root](builder)
}

// swapRequest carries the complete ordered input, including duplicate keys.
func swapRequest(table string, entries []*operatorfb.NeighbourEntryT) *xgrpc.FlatBuffer[operatorfb.SwapNeighboursRequest] {
	return packNeighbourRequest[operatorfb.SwapNeighboursRequest](&operatorfb.SwapNeighboursRequestT{
		TableName: table, Entries: entries,
	})
}

// neighbourEntries supplies one next hop with a fixed local MAC.
func neighbourEntries(nexthop string, destinationMAC [6]byte, device string) []*operatorfb.NeighbourEntryT {
	return []*operatorfb.NeighbourEntryT{{
		NextHop:      commonfb.NewIPAddressFromAddr(netip.MustParseAddr(nexthop)),
		LinkAddr:     commonfb.NewMACAddressEUI48(destinationMAC),
		HardwareAddr: commonfb.NewMACAddressEUI48([6]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}),
		Device:       device,
	}}
}

// entryRequest delivers one update to a named table or the default table.
func entryRequest(table, nexthop string, destinationMAC [6]byte, device string) *operatorfb.UpdateNeighboursRequest {
	return fbtest.Receive(packNeighbourRequest[operatorfb.UpdateNeighboursRequest](&operatorfb.UpdateNeighboursRequestT{
		TableName: table, Entries: neighbourEntries(nexthop, destinationMAC, device),
	}))
}

// removeRequest withdraws one next hop from a table.
func removeRequest(table, nexthop string) *operatorfb.RemoveNeighboursRequest {
	return fbtest.Receive(packNeighbourRequest[operatorfb.RemoveNeighboursRequest](&operatorfb.RemoveNeighboursRequestT{
		TableName: table, NextHops: []*commonfb.IPAddressT{commonfb.NewIPAddressFromAddr(netip.MustParseAddr(nexthop))},
	}))
}

// Test_NeighbourService_UpdateNeighbours_WakesOnlyOnHardwareRouteChange
// verifies that a neighbour configured over the wire reaches the reconcile
// loop only when it changes a hardware route.
func Test_NeighbourService_UpdateNeighbours_WakesOnlyOnHardwareRouteChange(t *testing.T) {
	service, fired := newNeighbourFixture(t)
	mac := [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}

	_, err := service.UpdateNeighbours(t.Context(), entryRequest("", "10.0.0.1", mac, "eth0"))
	require.NoError(t, err)
	require.Equal(t, 1, *fired, "a newly configured neighbour must reach the reconcile loop")

	_, err = service.UpdateNeighbours(t.Context(), entryRequest("", "10.0.0.1", mac, "eth0"))
	require.NoError(t, err)
	require.Equal(t, 1, *fired, "re-sending an unchanged neighbour must not reach the reconcile loop")

	changed := [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0x00}
	_, err = service.UpdateNeighbours(t.Context(), entryRequest("", "10.0.0.1", changed, "eth0"))
	require.NoError(t, err)
	require.Equal(t, 2, *fired, "a changed destination address must reach the reconcile loop")
}

// Test_NeighbourService_RemoveNeighbours_WakesOnlyWhenAnEntryGoesAway
// verifies that only a withdrawal that removes a nexthop reaches the loop.
func Test_NeighbourService_RemoveNeighbours_WakesOnlyWhenAnEntryGoesAway(t *testing.T) {
	service, fired := newNeighbourFixture(t)

	_, err := service.UpdateNeighbours(t.Context(), entryRequest("", "10.0.0.1", [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}, "eth0"))
	require.NoError(t, err)
	require.Equal(t, 1, *fired)

	_, err = service.RemoveNeighbours(t.Context(), removeRequest("", "10.0.0.2"))
	require.NoError(t, err)
	require.Equal(t, 1, *fired, "withdrawing an unknown neighbour must not reach the reconcile loop")

	_, err = service.RemoveNeighbours(t.Context(), removeRequest("", "10.0.0.1"))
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
				request := packNeighbourRequest[operatorfb.CreateNeighbourTableRequest](&operatorfb.CreateNeighbourTableRequestT{Name: "static"})
				_, err := service.CreateTable(t.Context(), fbtest.Receive(request))
				return err
			},
			code: codes.AlreadyExists,
		},
		{
			name: "update a missing table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				request := packNeighbourRequest[operatorfb.UpdateNeighbourTableRequest](&operatorfb.UpdateNeighbourTableRequestT{Name: "missing"})
				_, err := service.UpdateTable(t.Context(), fbtest.Receive(request))
				return err
			},
			code: codes.NotFound,
		},
		{
			name: "remove a missing table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				request := packNeighbourRequest[operatorfb.RemoveNeighbourTableRequest](&operatorfb.RemoveNeighbourTableRequestT{Name: "missing"})
				_, err := service.RemoveTable(t.Context(), fbtest.Receive(request))
				return err
			},
			code: codes.NotFound,
		},
		{
			name: "remove a built-in table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				request := packNeighbourRequest[operatorfb.RemoveNeighbourTableRequest](&operatorfb.RemoveNeighbourTableRequestT{Name: "static"})
				_, err := service.RemoveTable(t.Context(), fbtest.Receive(request))
				return err
			},
			code: codes.FailedPrecondition,
		},
		{
			name: "update neighbours of a missing table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				request := entryRequest("missing", "10.0.0.1", [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}, "eth0")
				_, err := service.UpdateNeighbours(t.Context(), request)
				return err
			},
			code: codes.NotFound,
		},
		{
			name: "remove neighbours of a missing table",
			call: func(t *testing.T, service *operator.NeighbourService) error {
				_, err := service.RemoveNeighbours(t.Context(), removeRequest("missing", "10.0.0.1"))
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

// Test_NeighbourService_TableNames verifies that creating a table requires a
// usable name and that unnamed table mutations do not target the static table.
func Test_NeighbourService_TableNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := startNeighbourPublisher(t).Neighbours
		for _, name := range []string{"", "\xff"} {
			create := packNeighbourRequest[operatorfb.CreateNeighbourTableRequest](&operatorfb.CreateNeighbourTableRequestT{
				Name: name,
			})
			_, err := client.CreateTable(requestContext(t), create)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		}

		update := packNeighbourRequest[operatorfb.UpdateNeighbourTableRequest](&operatorfb.UpdateNeighbourTableRequestT{})
		_, err := client.UpdateTable(requestContext(t), update)
		require.Equal(t, codes.NotFound, status.Code(err))
		remove := packNeighbourRequest[operatorfb.RemoveNeighbourTableRequest](&operatorfb.RemoveNeighbourTableRequestT{})
		_, err = client.RemoveTable(requestContext(t), remove)
		require.Equal(t, codes.NotFound, status.Code(err))
	})
}

// Test_NeighbourService_SourcePriorities verifies that per-source reads
// remain available when a lower priority number wins the merged view.
func Test_NeighbourService_SourcePriorities(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := startNeighbourPublisher(t).Neighbours
		update := packNeighbourRequest[operatorfb.UpdateNeighbourTableRequest](&operatorfb.UpdateNeighbourTableRequestT{
			Name: "publisher", DefaultPriority: 20,
		})
		_, err := client.UpdateTable(requestContext(t), update)
		require.NoError(t, err)

		const address = "2001:db8::1"
		entries := neighbourEntries(address, [6]byte{2, 0, 0, 0, 0, 1}, "eth0")
		entries[0].State = operatorfb.NeighbourStateNUD_FAILED
		entries[0].UpdatedAt = 123
		static := packNeighbourRequest[operatorfb.UpdateNeighboursRequest](&operatorfb.UpdateNeighboursRequestT{
			Entries: entries,
		})
		_, err = client.UpdateNeighbours(requestContext(t), static)
		require.NoError(t, err)

		list := func(table string) *operatorfb.NeighbourEntryT {
			t.Helper()
			request := packNeighbourRequest[operatorfb.ListNeighboursRequest](&operatorfb.ListNeighboursRequestT{
				TableName: table,
			})
			response, err := client.List(requestContext(t), request)
			require.NoError(t, err)
			require.Equal(t, 1, response.NeighboursLength())
			return response.UnPack().Neighbours[0]
		}

		_, err = client.SwapNeighbours(requestContext(t), swapRequest("publisher", entries))
		require.NoError(t, err)
		observed := list("publisher")
		require.Equal(t, "publisher", observed.Source)
		require.Equal(t, uint32(20), observed.Priority)
		require.Equal(t, operatorfb.NeighbourStateNUD_FAILED, observed.State)
		require.Equal(t, int64(123), observed.UpdatedAt)
		winner := list("")
		require.Equal(t, "static", winner.Source)
		require.Equal(t, operatorfb.NeighbourStateNUD_PERMANENT, winner.State)
		require.Greater(t, winner.UpdatedAt, observed.UpdatedAt)

		last := neighbourEntries(address, [6]byte{2, 0, 0, 0, 0, 2}, "eth1")[0]
		last.State = operatorfb.NeighbourStateNUD_STALE
		last.UpdatedAt = 456
		last.Priority = 1
		_, err = client.SwapNeighbours(requestContext(t), swapRequest("publisher", append(entries, last)))
		require.NoError(t, err)
		last.Source = "publisher"
		require.Equal(t, last, list(""))

		tables, err := client.ListTables(requestContext(t),
			packNeighbourRequest[operatorfb.ListNeighbourTablesRequest](&operatorfb.ListNeighbourTablesRequestT{}),
		)
		require.NoError(t, err)
		require.ElementsMatch(t, []*operatorfb.NeighbourTableInfoT{
			{Name: "static", DefaultPriority: 10, EntryCount: 1, BuiltIn: true},
			{Name: "publisher", DefaultPriority: 20, EntryCount: 1},
		}, tables.UnPack().Tables)

		invalid := neighbourEntries(address, [6]byte{}, "eth2")
		invalid[0].NextHop = nil
		_, err = client.SwapNeighbours(requestContext(t), swapRequest("publisher", append(entries, invalid...)))
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Equal(t, last, list(""))

		_, err = client.SwapNeighbours(requestContext(t), swapRequest("publisher", nil))
		require.NoError(t, err)
		require.Equal(t, winner, list(""))
		remove := packNeighbourRequest[operatorfb.RemoveNeighbourTableRequest](&operatorfb.RemoveNeighbourTableRequestT{
			Name: "publisher",
		})
		_, err = client.RemoveTable(requestContext(t), remove)
		require.NoError(t, err)
		_, err = client.List(requestContext(t),
			packNeighbourRequest[operatorfb.ListNeighboursRequest](&operatorfb.ListNeighboursRequestT{TableName: "publisher"}),
		)
		require.Equal(t, codes.NotFound, status.Code(err))
	})
}
