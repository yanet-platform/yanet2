package operator_test

import (
	"context"
	"net"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/readiness"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	sidecar "github.com/yanet-platform/yanet2/operators/neighbour-sidecar/internal/operator"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	operatorpb "github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
)

type snapshotReceiver struct {
	operatorpb.UnimplementedNeighbourServiceServer
	table *neigh.NeighTable
}

func (m *snapshotReceiver) SwapNeighbours(ctx context.Context, req *operatorpb.SwapNeighboursRequest) (*operatorpb.SwapNeighboursResponse, error) {
	entries, err := req.ToNeighbourEntries()
	if err != nil {
		return nil, err
	}
	return &operatorpb.SwapNeighboursResponse{}, m.table.SwapSourceContext(ctx, req.Table, entries)
}

// Test_Publisher_ScopedReplacement verifies that the receiving table retains
// both MACs until the sidecar publishes an empty observation.
func Test_Publisher_ScopedReplacement(t *testing.T) {
	source, destination := neigh.NewNeighTable(), neigh.NewNeighTable()
	for _, table := range []*neigh.NeighTable{source, destination} {
		_, err := table.CreateSource("kernel", 100, false)
		require.NoError(t, err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	operatorpb.RegisterNeighbourServiceServer(server, &snapshotReceiver{table: destination})
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		if err := <-done; err != grpc.ErrServerStopped {
			require.NoError(t, err)
		}
	})
	var cfg sidecar.Config
	cfg.Default()
	cfg.TableName = xcfg.MustNonEmptyString("kernel")
	cfg.Gateways = []operator.GatewayConfig{{Name: "route", Endpoint: xcfg.MustNonEmptyString(listener.Addr().String())}}
	tracker := readiness.NewTracker([]readiness.ScopeSpec{{Name: "publication"}})
	publisher, err := sidecar.NewPublisher(&cfg, tracker)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, publisher.Close()) })
	addr := netip.MustParseAddr("fe80::2")
	for _, index := range []uint32{101, 102} {
		require.NoError(t, source.Add("kernel", []neigh.NeighbourEntry{{
			NextHop: addr, Ifindex: index,
			HardwareRoute: neigh.HardwareRoute{Device: "port", DestinationMAC: [6]byte{2, 0, 0, 0, 0, byte(index)}},
		}}))
	}
	require.NoError(t, publisher.Apply(t.Context(), source.View()))
	for _, index := range []uint32{101, 102} {
		entry, ok := destination.View().Lookup(neigh.Key{Addr: addr, Ifindex: index})
		require.True(t, ok)
		require.Equal(t, byte(index), entry.HardwareRoute.DestinationMAC[5])
	}
	require.NoError(t, source.SwapSource("kernel", nil))
	require.NoError(t, publisher.Apply(t.Context(), source.View()))
	require.Zero(t, destination.View().Len())
}
