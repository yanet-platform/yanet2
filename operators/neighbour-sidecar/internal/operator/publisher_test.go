package operator_test

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/rcucache"
	"github.com/yanet-platform/yanet2/common/go/readiness"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	sidecar "github.com/yanet-platform/yanet2/operators/neighbour-sidecar/internal/operator"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

// snapshotReceiver simulates a missing table, a lost reply and a race to
// recreate the table before the withdrawal.
type snapshotReceiver struct {
	operatorfb.UnimplementedNeighbourServiceServer
	mu      sync.Mutex
	creates []*operatorfb.CreateNeighbourTableRequestT
	swaps   []*operatorfb.SwapNeighboursRequest
}

func (m *snapshotReceiver) CreateTable(
	ctx context.Context,
	request *operatorfb.CreateNeighbourTableRequest,
) (*xgrpc.FlatBuffer[operatorfb.CreateNeighbourTableResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.creates = append(m.creates, request.UnPack())
	if len(m.creates) == 2 {
		return nil, status.Error(codes.AlreadyExists, "another publisher recreated the table")
	}
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&operatorfb.CreateNeighbourTableResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[operatorfb.CreateNeighbourTableResponse](builder), nil
}

func (m *snapshotReceiver) SwapNeighbours(
	ctx context.Context,
	request *operatorfb.SwapNeighboursRequest,
) (*xgrpc.FlatBuffer[operatorfb.SwapNeighboursResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.swaps = append(m.swaps, request)
	switch len(m.swaps) {
	case 1, 4:
		return nil, status.Error(codes.NotFound, "table absent")
	case 2:
		return nil, status.Error(codes.Unavailable, "lost acknowledgement")
	}
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&operatorfb.SwapNeighboursResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[operatorfb.SwapNeighboursResponse](builder), nil
}

// CheckDelivery requires the same source and complete observation on every
// retry before the final empty publication.
func (m *snapshotReceiver) CheckDelivery(t *testing.T, config *sidecar.Config, entries map[netip.Addr]neigh.NeighbourEntry) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	table := config.TableName.Unwrap()
	create := &operatorfb.CreateNeighbourTableRequestT{Name: table, DefaultPriority: config.DefaultPriority}
	require.Equal(t, []*operatorfb.CreateNeighbourTableRequestT{create, create}, m.creates)
	require.Len(t, m.swaps, 5)
	for idx, request := range m.swaps {
		require.Equal(t, table, string(request.TableName()))
		if idx < 3 {
			received, err := request.ToNeighbourEntries()
			require.NoError(t, err)
			require.Equal(t, entries, received)
		} else {
			require.Zero(t, request.EntriesLength())
		}
	}
}

// Test_Publisher_RetryAfterLostReply verifies that readiness waits for the
// first acknowledgement and a missing table triggers a withdrawal retry.
func Test_Publisher_RetryAfterLostReply(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	receiver := &snapshotReceiver{}
	server := grpc.NewServer(grpc.UnaryInterceptor(xgrpc.ValidateUnaryInterceptor()))
	operatorfb.RegisterNeighbourServiceServer(server, receiver)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	var config sidecar.Config
	config.Default()
	config.Gateways = []operator.GatewayConfig{{
		Name: "route", Endpoint: xcfg.MustNonEmptyString(listener.Addr().String()),
	}}
	tracker := readiness.NewTracker([]readiness.ScopeSpec{{Name: "publication"}})
	publisher, err := sidecar.NewPublisher(&config, tracker)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, publisher.Close()) })

	address := netip.MustParseAddr("::ffff:192.0.2.1")
	entries := map[netip.Addr]neigh.NeighbourEntry{
		address: {
			NextHop: address,
			HardwareRoute: neigh.HardwareRoute{
				SourceMAC:      [6]byte{2, 0, 0, 0, 0, 1},
				DestinationMAC: [6]byte{2, 0, 0, 0, 0, 2},
				Device:         "dpdk0",
			},
			State:     neigh.NeighbourState(operatorfb.NeighbourStateNUD_STALE),
			UpdatedAt: time.Unix(1_800_000_000, 0),
			Priority:  7,
		},
	}
	view := rcucache.NewCache(entries).View()
	err = publisher.Apply(t.Context(), view)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, readinessfb.StateSTATE_UNKNOWN, tracker.Ready().Scopes[0].State)

	require.NoError(t, publisher.Apply(t.Context(), view))
	require.Equal(t, readinessfb.StateSTATE_READY, tracker.Ready().Scopes[0].State)
	require.NoError(t, publisher.Apply(t.Context(), neigh.NexthopCacheView{}))
	receiver.CheckDelivery(t, &config, entries)
}
