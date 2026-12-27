package operator

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/readiness"
	"github.com/yanet-platform/yanet2/common/go/testutils/memnet"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	birdadapter "github.com/yanet-platform/yanet2/operators/bird-adapter"
	adapterfb "github.com/yanet-platform/yanet2/operators/bird-adapter/adapterfb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

// mustNetwork builds the wire prefix message from a CIDR string.
func mustNetwork(t *testing.T, s string) *commonfb.IPPrefixT {
	t.Helper()

	builder := flatbuffers.NewBuilder(0)
	offset, err := commonfb.PutIPPrefix(builder, netip.MustParsePrefix(s))
	require.NoError(t, err)
	builder.Finish(offset)
	return commonfb.GetRootAsIPPrefix(builder.FinishedBytes(), 0).UnPack()
}

// routeRequest passes a fixture through the codec before calling a handler.
func routeRequest[Root any](request interface {
	Pack(*flatbuffers.Builder) flatbuffers.UOffsetT
}) *Root {
	return fbtest.Receive(operatorReply[Root](request))
}

// feedRIBTestStream supplies a finite sequence of updates and accepts the
// summary sent when the stream reaches its end.
type feedRIBTestStream struct {
	grpc.ServerStream
	ctx           context.Context
	updates       []*operatorfb.FeedRIBRequestT
	index         int
	terminalErr   error
	cancelOnError context.CancelFunc
}

func (m *feedRIBTestStream) Context() context.Context {
	return m.ctx
}

func (m *feedRIBTestStream) Recv() (*operatorfb.FeedRIBRequest, error) {
	if m.index == len(m.updates) {
		if m.terminalErr != nil {
			if m.cancelOnError != nil {
				m.cancelOnError()
			}
			return nil, m.terminalErr
		}
		return nil, io.EOF
	}

	update := m.updates[m.index]
	m.index++
	return routeRequest[operatorfb.FeedRIBRequest](update), nil
}

func (m *feedRIBTestStream) SendAndClose(*xgrpc.FlatBuffer[operatorfb.UpdateSummary]) error {
	return nil
}

// channelFeedRIBStream lets tests control when a reader receives each
// message. Closing the channel or canceling the stream unblocks a read.
//
// Only delivered messages count toward the read-ahead bound.
type channelFeedRIBStream struct {
	grpc.ServerStream
	ctx       context.Context
	updates   chan *operatorfb.FeedRIBRequestT
	recvCount int
}

// newChannelFeedRIBStream bounds the updates a test can queue before a read.
func newChannelFeedRIBStream(ctx context.Context, capacity int) *channelFeedRIBStream {
	return &channelFeedRIBStream{
		ctx:     ctx,
		updates: make(chan *operatorfb.FeedRIBRequestT, capacity),
	}
}

func (m *channelFeedRIBStream) Context() context.Context {
	return m.ctx
}

func (m *channelFeedRIBStream) Recv() (*operatorfb.FeedRIBRequest, error) {
	select {
	case <-m.ctx.Done():
		return nil, m.ctx.Err()
	case update, ok := <-m.updates:
		if !ok {
			return nil, io.EOF
		}
		m.recvCount++
		return routeRequest[operatorfb.FeedRIBRequest](update), nil
	}
}

func (m *channelFeedRIBStream) SendAndClose(*xgrpc.FlatBuffer[operatorfb.UpdateSummary]) error {
	return nil
}

// TestShowRoutes_StaticECMP_BothBest verifies that two static ECMP nexthops
// for the same prefix both carry is_best=true.
func TestShowRoutes_StaticECMP_BothBest(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable())

	nh1 := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.168.1.1"))
	nh2 := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.168.1.2"))

	_, err := svc.InsertRoute(t.Context(), routeRequest[operatorfb.InsertRouteRequest](&operatorfb.InsertRouteRequestT{
		Name:         "route0",
		Prefix:       mustNetwork(t, "10.0.0.0/24"),
		NexthopAddrs: []*commonfb.IPAddressT{nh1, nh2},
		SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC,
	}))
	require.NoError(t, err)

	resp, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
	require.NoError(t, err)
	shown := fbtest.Receive(resp)
	require.Equal(t, 2, shown.RoutesLength(), "both ECMP nexthops must appear")
	var route operatorfb.Route
	for idx := range shown.RoutesLength() {
		shown.Routes(&route, idx)
		require.True(t, route.IsBest(), "static ECMP nexthop must have is_best=true")
	}
}

// TestShowRoutes_BirdDifferentPref_OnlyBetterIsBest verifies that when two
// bird routes for the same prefix differ in Pref, only the higher-Pref route
// carries is_best=true.
func TestShowRoutes_BirdDifferentPref_OnlyBetterIsBest(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable())

	// Insert the lower-Pref route first so ordering is not insertion-order.
	_, err := svc.InsertRoute(t.Context(), routeRequest[operatorfb.InsertRouteRequest](&operatorfb.InsertRouteRequestT{
		Name:         "route0",
		Prefix:       mustNetwork(t, "10.1.0.0/24"),
		NexthopAddrs: []*commonfb.IPAddressT{commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.2"))},
		SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC,
	}))
	require.NoError(t, err)

	// Use the RIB directly to insert two bird routes with distinct Prefs via
	// the operator's RIB, accessed through the service internals.
	ribRef := svc.getOrCreateRib("route0")
	sessionID := ribRef.NewSession()

	p1 := netip.MustParseAddr("192.0.2.1")
	p2 := netip.MustParseAddr("192.0.2.2")
	pfx := netip.MustParsePrefix("10.1.0.0/24")

	require.True(t, ribRef.Update(
		sessionID,
		rib.Route{
			Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.10"), Peer: p1,
			SourceID: rib.RouteSourceBird, Pref: 200, ASPathLen: 3,
		},
		rib.Route{
			Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.20"), Peer: p2,
			SourceID: rib.RouteSourceBird, Pref: 100, ASPathLen: 2,
		},
	))

	resp, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
	require.NoError(t, err)

	type path struct {
		best   bool
		length uint32
	}
	byNexthop := map[string]path{}
	shown := fbtest.Receive(resp)
	var route operatorfb.Route
	for idx := range shown.RoutesLength() {
		require.True(t, shown.Routes(&route, idx))
		addr, addrErr := route.NextHop(nil).ToAddr()
		require.NoError(t, addrErr)
		byNexthop[addr.String()] = path{best: route.IsBest(), length: route.AsPathLen()}
	}

	require.Equal(t, map[string]path{
		"10.0.0.10": {best: true, length: 3},
		"10.0.0.20": {best: false, length: 2},
		"10.0.0.2":  {best: true},
	}, byNexthop)
}

// TestShowRoutes_UnknownConfig_NotFound verifies that ShowRoutes reports
// NotFound for a config name that was never registered, distinguishing it
// from a registered config that genuinely holds no routes.
func TestShowRoutes_UnknownConfig_NotFound(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable())

	_, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "missing"}))
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestShowRoutes_EmptyConfig_Success verifies that a registered config with
// no routes still returns a normal empty success.
func TestShowRoutes_EmptyConfig_Success(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable())
	svc.getOrCreateRib("route0")

	resp, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(resp).RoutesLength())
}

// TestLookupRoute_ThreeWay verifies that LookupRoute distinguishes an
// unknown config (NotFound) from a registered config with no matching route
// (empty success) and from a registered config with a match (the route).
func TestLookupRoute_ThreeWay(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable())

	addr := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.1"))

	t.Run("unknown config", func(t *testing.T) {
		_, err := svc.LookupRoute(t.Context(), routeRequest[operatorfb.LookupRouteRequest](&operatorfb.LookupRouteRequestT{Name: "missing", IpAddr: addr}))
		require.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("no matching route", func(t *testing.T) {
		svc.getOrCreateRib("route0")

		resp, err := svc.LookupRoute(t.Context(), routeRequest[operatorfb.LookupRouteRequest](&operatorfb.LookupRouteRequestT{Name: "route0", IpAddr: addr}))
		require.NoError(t, err)
		require.Zero(t, fbtest.Receive(resp).RoutesLength())
	})

	t.Run("matching route", func(t *testing.T) {
		_, err := svc.InsertRoute(t.Context(), routeRequest[operatorfb.InsertRouteRequest](&operatorfb.InsertRouteRequestT{
			Name:         "route0",
			Prefix:       mustNetwork(t, "10.0.0.0/24"),
			NexthopAddrs: []*commonfb.IPAddressT{commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.168.1.1"))},
			SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC,
		}))
		require.NoError(t, err)

		resp, err := svc.LookupRoute(t.Context(), routeRequest[operatorfb.LookupRouteRequest](&operatorfb.LookupRouteRequestT{Name: "route0", IpAddr: addr}))
		require.NoError(t, err)
		matched, err := fbtest.Receive(resp).Prefix(nil).ToPrefix()
		require.NoError(t, err)
		require.Equal(t, netip.MustParsePrefix("10.0.0.0/24"), matched)
		require.Equal(t, 1, fbtest.Receive(resp).RoutesLength())
	})
}

// Test_RouteService_FeedRIB_FirstNameOwnsSession verifies that the first
// update selects the RIB and later names do not redirect the session.
func Test_RouteService_FeedRIB_FirstNameOwnsSession(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable())

	stream := &feedRIBTestStream{ctx: t.Context(), updates: []*operatorfb.FeedRIBRequestT{
		{
			Name: "route0",
			Updates: []*operatorfb.UpdateT{{
				Route: &operatorfb.RouteT{
					Prefix:  mustNetwork(t, "10.0.0.0/24"),
					NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
					Peer:    commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
				},
			}},
		},
		{
			Name: "other",
			Updates: []*operatorfb.UpdateT{{
				Route: &operatorfb.RouteT{
					Prefix:  mustNetwork(t, "10.1.0.0/24"),
					NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.2")),
					Peer:    commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.2")),
				},
			}},
		},
	}}

	require.NoError(t, svc.FeedRIB(stream))

	response, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
	require.NoError(t, err)
	require.Equal(t, 2, fbtest.Receive(response).RoutesLength())
	_, ok := svc.ribs.Get("other")
	require.False(t, ok, "a later update name must not create another session RIB")
}

// Test_RouteService_FeedRIB_HeartbeatStartsSession verifies that a stream
// carrying only heartbeats starts its session, so an import whose BIRD
// table is empty still takes the RIB over, and that the heartbeats
// themselves report no change.
func Test_RouteService_FeedRIB_HeartbeatStartsSession(t *testing.T) {
	sessionStarts := 0
	changes := 0
	svc := NewRouteService(neigh.NewNeighTable(),
		WithRouteServiceOnRIBSessionStart(func(string, uint64) { sessionStarts++ }),
		WithRouteServiceOnChanged(func() { changes++ }),
	)
	defer func() {
		require.NoError(t, svc.Close())
	}()

	stream := &feedRIBTestStream{ctx: t.Context(), updates: []*operatorfb.FeedRIBRequestT{
		{Name: "route0", Heartbeat: true},
		{Name: "route0", Heartbeat: true},
	}}
	require.NoError(t, svc.FeedRIB(stream))

	require.Equal(t, 1, sessionStarts)
	require.Equal(t, 1, changes, "only the end of the stream may report a change")
	_, ok := svc.ribs.Get("route0")
	require.True(t, ok, "the session must create its RIB")
}

// Test_RouteService_FeedRIB_NewSessionSweepsOpenPredecessor verifies that a
// new session removes, one RIB TTL after it started, the routes of an older
// session it did not send again, even while the older stream stays open.
func Test_RouteService_FeedRIB_NewSessionSweepsOpenPredecessor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ttl = 5 * time.Minute
		svc := NewRouteService(neigh.NewNeighTable(), WithRouteServiceRIBTTL(ttl))
		old := &operatorfb.RouteT{
			Prefix:  mustNetwork(t, "10.0.0.0/24"),
			NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
			Peer:    commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
			Source:  operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
		}
		streamA := newChannelFeedRIBStream(t.Context(), 0)
		streamB := newChannelFeedRIBStream(t.Context(), 0)
		var feeds errgroup.Group
		feeds.Go(func() error { return svc.FeedRIB(streamA) })
		feeds.Go(func() error { return svc.FeedRIB(streamB) })
		routes := func() int {
			response, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
			require.NoError(t, err)
			return fbtest.Receive(response).RoutesLength()
		}

		streamA.updates <- &operatorfb.FeedRIBRequestT{Name: "route0", Updates: []*operatorfb.UpdateT{{Route: old}}}
		streamA.updates <- &operatorfb.FeedRIBRequestT{Name: "route0"}
		synctest.Wait()
		require.Equal(t, 1, routes())

		// A stays open: only the start of B can schedule the sweep.
		streamB.updates <- &operatorfb.FeedRIBRequestT{Name: "route0", Heartbeat: true}
		synctest.Wait()

		time.Sleep(ttl - time.Nanosecond)
		synctest.Wait()
		require.Equal(t, 1, routes(), "the old route must stay until the RIB TTL")
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Equal(t, 0, routes(), "the old route must go one RIB TTL after the new session started")

		close(streamA.updates)
		close(streamB.updates)
		require.NoError(t, feeds.Wait())
		require.NoError(t, svc.Close())
	})
}

// Test_RouteService_FeedRIB_HeartbeatChangesNoRoutes verifies that a
// heartbeat inside an active session leaves the RIB alone, even when it
// carries a route withdrawal, and that the stream keeps reading after it.
func Test_RouteService_FeedRIB_HeartbeatChangesNoRoutes(t *testing.T) {
	route := &operatorfb.RouteT{
		Prefix:  mustNetwork(t, "10.0.0.0/24"),
		NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
		Peer:    commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
	}
	updates := 0
	svc := NewRouteService(neigh.NewNeighTable(),
		WithRouteServiceOnRIBUpdate(func(n int) { updates += n }),
	)

	stream := &feedRIBTestStream{ctx: t.Context(), updates: []*operatorfb.FeedRIBRequestT{
		{Name: "route0", Updates: []*operatorfb.UpdateT{{Route: route}}},
		{Name: "route0"},
		{Name: "route0", Heartbeat: true, Updates: []*operatorfb.UpdateT{{IsDelete: true, Route: route}}},
		{Name: "route0", Heartbeat: true},
	}}
	require.NoError(t, svc.FeedRIB(stream))

	require.Equal(t, len(stream.updates), stream.index,
		"an active session must read on past its heartbeats",
	)
	require.Equal(t, 1, updates)
	response, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
	require.NoError(t, err)
	require.Equal(t, 1, fbtest.Receive(response).RoutesLength())
}

// Test_RouteService_FeedRIB_OrderedChanges verifies that the route changes
// of a batch are applied in order.
func Test_RouteService_FeedRIB_OrderedChanges(t *testing.T) {
	route := func(prefix string) *operatorfb.RouteT {
		return &operatorfb.RouteT{
			Prefix:  mustNetwork(t, prefix),
			NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
			Peer:    commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
		}
	}
	cases := []struct {
		name     string
		update   *operatorfb.FeedRIBRequestT
		expected []string
	}{
		{
			name: "changes applied in order",
			update: &operatorfb.FeedRIBRequestT{Name: "route0", Updates: []*operatorfb.UpdateT{
				{Route: route("10.0.0.0/24")},
				{Route: route("10.0.1.0/24")},
				{Route: route("10.0.0.0/24"), IsDelete: true},
			}},
			expected: []string{"10.0.1.0/24"},
		},
		{
			name: "announce after withdrawal",
			update: &operatorfb.FeedRIBRequestT{Name: "route0", Updates: []*operatorfb.UpdateT{
				{Route: route("10.0.2.0/24"), IsDelete: true},
				{Route: route("10.0.2.0/24")},
			}},
			expected: []string{"10.0.2.0/24"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewRouteService(neigh.NewNeighTable())
			stream := &feedRIBTestStream{ctx: t.Context(), updates: []*operatorfb.FeedRIBRequestT{tc.update, {Name: "route0"}}}
			require.NoError(t, svc.FeedRIB(stream))

			response, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
			require.NoError(t, err)
			var prefixes []string
			routes := fbtest.Receive(response)
			var shown operatorfb.Route
			for idx := range routes.RoutesLength() {
				routes.Routes(&shown, idx)
				prefix, err := shown.Prefix(nil).ToPrefix()
				require.NoError(t, err)
				prefixes = append(prefixes, prefix.String())
			}
			require.Equal(t, tc.expected, prefixes)
		})
	}
}

// Test_RouteService_FeedRIB_ReadAhead verifies that a blocked writer permits
// one queued message and one more receive, regardless of message type.
func Test_RouteService_FeedRIB_ReadAhead(t *testing.T) {
	flush := &operatorfb.FeedRIBRequestT{Name: "route0"}
	heartbeat := &operatorfb.FeedRIBRequestT{Name: "route0", Heartbeat: true}
	for _, tc := range []struct {
		name    string
		between []*operatorfb.FeedRIBRequestT
	}{
		{name: "consecutive batches"},
		{name: "intervening flush", between: []*operatorfb.FeedRIBRequestT{flush}},
		{name: "consecutive flushes", between: []*operatorfb.FeedRIBRequestT{flush, flush}},
		{name: "intervening heartbeat", between: []*operatorfb.FeedRIBRequestT{heartbeat}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				resume := make(chan struct{})
				service := NewRouteService(neigh.NewNeighTable(),
					WithRouteServiceOnRIBSessionStart(func(string, uint64) { <-resume }),
				)
				defer service.Close()
				stream := newChannelFeedRIBStream(t.Context(), 4+len(tc.between))
				stream.updates <- mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100)
				for _, message := range tc.between {
					stream.updates <- message
				}
				stream.updates <- mplsUpdate(t, "10.0.1.0/24", "192.0.2.1", 100)
				stream.updates <- mplsUpdate(t, "10.0.2.0/24", "192.0.2.1", 100)
				stream.updates <- mplsUpdate(t, "10.0.3.0/24", "192.0.2.1", 100)
				close(stream.updates)

				var workers errgroup.Group
				workers.Go(func() error { return service.FeedRIB(stream) })
				synctest.Wait()
				read := stream.recvCount
				close(resume)
				require.NoError(t, workers.Wait())
				require.Equal(t, 3, read)
				require.Len(t, mplsPrefixes(t, service), 4)
			})
		})
	}
}

// Test_RouteService_FeedRIB_CanceledStream verifies that cancellation
// ends an idle stream and reaches the caller.
func Test_RouteService_FeedRIB_CanceledStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := NewRouteService(neigh.NewNeighTable())
		defer service.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stream := newChannelFeedRIBStream(ctx, 0)
		var workers errgroup.Group
		workers.Go(func() error { return service.FeedRIB(stream) })
		synctest.Wait()
		cancel()
		require.ErrorIs(t, workers.Wait(), context.Canceled)
	})
}

// Test_RouteService_FeedRIB_FlushBeforeIdle verifies that a flush reaches
// the publisher even while the next receive is blocked.
func Test_RouteService_FeedRIB_FlushBeforeIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		changes := 0
		service := NewRouteService(neigh.NewNeighTable(),
			WithRouteServiceOnMPLSChanged(func() { changes++ }),
		)
		defer service.Close()
		stream := newChannelFeedRIBStream(t.Context(), 0)
		var workers errgroup.Group
		workers.Go(func() error { return service.FeedRIB(stream) })
		stream.updates <- mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100)
		stream.updates <- &operatorfb.FeedRIBRequestT{Name: "route0"}
		synctest.Wait()
		beforeClose := changes
		close(stream.updates)
		require.NoError(t, workers.Wait())
		require.Equal(t, 1, beforeClose)
	})
}

// Test_RouteService_FeedRIB_ReceiveError verifies that the final
// receive error follows all earlier changes and flushes.
func Test_RouteService_FeedRIB_ReceiveError(t *testing.T) {
	mplsChanges, changesAtSessionEnd := 0, -1
	service := NewRouteService(neigh.NewNeighTable(),
		WithRouteServiceOnMPLSChanged(func() { mplsChanges++ }),
		WithRouteServiceOnRIBSessionEnd(func(string, uint64) {
			changesAtSessionEnd = mplsChanges
		}),
	)
	defer service.Close()
	first := mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100)
	second := mplsUpdate(t, "10.0.1.0/24", "192.0.2.1", 200)
	stream := &feedRIBTestStream{
		ctx:         t.Context(),
		terminalErr: io.ErrUnexpectedEOF,
		updates: []*operatorfb.FeedRIBRequestT{
			first,
			{Name: "route0", Heartbeat: true},
			second,
			{Name: "route0"},
		},
	}
	require.ErrorIs(t, service.FeedRIB(stream), io.ErrUnexpectedEOF)
	require.Equal(t, 1, changesAtSessionEnd)
	require.ElementsMatch(t, []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/24"),
		netip.MustParsePrefix("10.0.1.0/24"),
	}, mplsPrefixes(t, service))
}

// Test_RouteService_FeedRIB_ReceiveErrorAfterCancellation verifies that
// a transport error survives stream cancellation with a full queue.
func Test_RouteService_FeedRIB_ReceiveErrorAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		resume := make(chan struct{})
		service := NewRouteService(neigh.NewNeighTable(),
			WithRouteServiceOnRIBSessionStart(func(string, uint64) { <-resume }),
		)
		defer service.Close()
		stream := &feedRIBTestStream{
			ctx:           ctx,
			terminalErr:   status.Error(codes.ResourceExhausted, "message too large"),
			cancelOnError: cancel,
			updates: []*operatorfb.FeedRIBRequestT{
				mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100),
				mplsUpdate(t, "10.0.1.0/24", "192.0.2.1", 200),
			},
		}
		var workers errgroup.Group
		workers.Go(func() error { return service.FeedRIB(stream) })
		synctest.Wait()
		canceled := ctx.Err()
		close(resume)
		err := workers.Wait()
		require.ErrorIs(t, canceled, context.Canceled)
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
		require.Len(t, mplsPrefixes(t, service), 2)
	})
}

// Test_RouteService_FeedRIB_SupersededBatch verifies that a pending
// batch cannot overwrite a newer session or strand the reader.
func Test_RouteService_FeedRIB_SupersededBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resume := make(chan struct{})
		service := NewRouteService(neigh.NewNeighTable(),
			WithRouteServiceRIBTTL(time.Hour),
			WithRouteServiceOnRIBSessionStart(func(_ string, session uint64) {
				if session == 1 {
					<-resume
				}
			}),
		)
		defer service.Close()
		older := newChannelFeedRIBStream(t.Context(), 3)
		older.updates <- mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100)
		older.updates <- &operatorfb.FeedRIBRequestT{Name: "route0"}
		older.updates <- mplsUpdate(t, "10.0.1.0/24", "192.0.2.1", 100)
		var workers errgroup.Group
		workers.Go(func() error { return service.FeedRIB(older) })
		synctest.Wait()
		newer := &feedRIBTestStream{ctx: t.Context(), updates: []*operatorfb.FeedRIBRequestT{
			mplsUpdate(t, "10.1.0.0/24", "192.0.2.2", 200),
		}}
		err := service.FeedRIB(newer)
		close(resume)
		require.NoError(t, err)
		require.NoError(t, workers.Wait())
		require.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.1.0.0/24")}, mplsPrefixes(t, service))
	})
}

// Test_RouteService_FeedRIB_SupersededSessionUpdateRejected verifies that
// a superseded stream's late announce or withdraw is rejected.
//
// The route keeps the newer stream's attributes; the rejected write is not
// counted by the update callback, and the stream stops reading and ends
// cleanly instead of hanging or erroring. A cleanup pass targeting the
// superseded session afterward still leaves the route in place.
func Test_RouteService_FeedRIB_SupersededSessionUpdateRejected(t *testing.T) {
	cases := []struct {
		name     string
		isDelete bool
	}{
		{name: "announce"},
		{name: "withdraw", isDelete: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sessionStarted := make(chan uint64, 2)
				routeApplied := make(chan struct{}, 2)
				var onUpdateCount atomic.Int64
				svc := NewRouteService(
					neigh.NewNeighTable(),
					// A long TTL keeps the service's own scheduled cleanup
					// pending instead of running during the test; Close cancels
					// the pending cleanup once the assertions below are done.
					WithRouteServiceRIBTTL(time.Hour),
					WithRouteServiceOnRIBSessionStart(func(name string, sessionID uint64) {
						sessionStarted <- sessionID
					}),
					WithRouteServiceOnRIBUpdate(func(int) {
						onUpdateCount.Add(1)
						routeApplied <- struct{}{}
					}),
				)
				defer func() {
					require.NoError(t, svc.Close())
				}()

				peer := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1"))
				fromA := &operatorfb.RouteT{
					Prefix:  mustNetwork(t, "10.0.0.0/24"),
					NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
					Peer:    peer,
					Source:  operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
				}
				fromB := &operatorfb.RouteT{
					Prefix:  mustNetwork(t, "10.0.0.0/24"),
					NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.2")),
					Peer:    peer,
					Source:  operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
				}

				// Queue three more batches to check the read-ahead bound.
				streamA := newChannelFeedRIBStream(t.Context(), 5)
				streamB := newChannelFeedRIBStream(t.Context(), 0)

				// Closing is idempotent and also runs at cleanup, so a failed
				// require partway through cannot leave either FeedRIB call
				// blocked in Recv forever.
				closeStreamA := sync.OnceFunc(func() { close(streamA.updates) })
				closeStreamB := sync.OnceFunc(func() { close(streamB.updates) })
				t.Cleanup(closeStreamA)
				t.Cleanup(closeStreamB)

				// A and B are waited on independently, since B's stream must
				// stay open past A's own end for the assertions below.
				var groupA, groupB errgroup.Group
				groupA.Go(func() error { return svc.FeedRIB(streamA) })
				streamA.updates <- &operatorfb.FeedRIBRequestT{Name: "route0", Updates: []*operatorfb.UpdateT{{Route: fromA}}}

				sessionA := receiveEvent(t, sessionStarted, "A's session to start")
				require.Equal(t, uint64(1), sessionA, "setup: A's session must start first")

				// A's route is committed before B can supersede it.
				receiveEvent(t, routeApplied, "A's route to be applied")

				groupB.Go(func() error { return svc.FeedRIB(streamB) })
				streamB.updates <- &operatorfb.FeedRIBRequestT{Name: "route0", Updates: []*operatorfb.UpdateT{{Route: fromB}}}

				sessionB := receiveEvent(t, sessionStarted, "B's session to start")
				require.Equal(t, uint64(2), sessionB, "setup: B's session must supersede A's")

				// B's route is committed before the late send below.
				receiveEvent(t, routeApplied, "B's route to be applied")

				// A's session is already superseded by the time this reaches the
				// service, so this send is rejected by the RIB's own fence.
				streamA.updates <- &operatorfb.FeedRIBRequestT{Name: "route0", Updates: []*operatorfb.UpdateT{{Route: fromA, IsDelete: tc.isDelete}}}
				for range 3 {
					streamA.updates <- &operatorfb.FeedRIBRequestT{Name: "route0", Updates: []*operatorfb.UpdateT{{Route: fromA}}}
				}
				closeStreamA()
				require.NoError(t, groupA.Wait(), "A's FeedRIB call must end cleanly despite the rejection")

				synctest.Wait()
				require.GreaterOrEqual(t, streamA.recvCount, 2)
				require.LessOrEqual(t, streamA.recvCount, 4, "at most two messages may be read ahead")

				ribRef, ribExists := svc.getRib("route0")
				require.True(t, ribExists, "the RIB must already exist after FeedRIB created it")
				// Run the superseded session's cleanup synchronously, standing
				// in for the service's own long-TTL scheduled pass so the
				// outcome below does not depend on winning a background race.
				ribRef.CleanupTask(sessionA, make(chan bool), 0)

				_, routes, ok := ribRef.LongestMatch(netip.MustParseAddr("10.0.0.1"))
				require.True(t, ok, "the prefix must still be present after A's rejected send and cleanup")
				require.Len(t, routes.Routes, 1,
					"A's rejected send must not change the route set, and cleanup of the superseded session must not remove B's route")
				require.Equal(t, sessionB, routes.Routes[0].SessionID, "the surviving route must keep B's session id")
				require.Equal(t, netip.MustParseAddr("192.0.2.2"), routes.Routes[0].NextHop,
					"the surviving route must keep B's attributes")

				closeStreamB()
				require.NoError(t, groupB.Wait(), "B's FeedRIB call must end cleanly")

				require.Equal(t, int64(2), onUpdateCount.Load(),
					"A's rejected write must not be counted by the update callback")
			})
		})
	}
}

// Test_RouteService_FeedRIB_SupersededSessionNonWritingUpdateRejected
// verifies that a late flush, heartbeat or invalid route ends a stale stream.
//
// Only stream cleanup wakes the reconcile loop. Both streams end cleanly.
func Test_RouteService_FeedRIB_SupersededSessionNonWritingUpdateRejected(t *testing.T) {
	cases := []struct {
		name          string
		unconvertible bool
		heartbeat     bool
	}{
		{name: "flush"},
		{name: "unconvertible route", unconvertible: true},
		{name: "heartbeat", heartbeat: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sessionStarted := make(chan uint64, 2)
				routeApplied := make(chan struct{}, 2)
				var onChangedCount atomic.Int64
				svc := NewRouteService(
					neigh.NewNeighTable(),
					WithRouteServiceRIBTTL(time.Hour),
					WithRouteServiceOnRIBSessionStart(func(name string, sessionID uint64) {
						sessionStarted <- sessionID
					}),
					WithRouteServiceOnRIBUpdate(func(int) {
						routeApplied <- struct{}{}
					}),
					WithRouteServiceOnChanged(func() { onChangedCount.Add(1) }),
				)
				defer func() {
					require.NoError(t, svc.Close())
				}()

				peer := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1"))
				fromA := &operatorfb.RouteT{
					Prefix:  mustNetwork(t, "10.0.0.0/24"),
					NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
					Peer:    peer,
					Source:  operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
				}
				fromB := &operatorfb.RouteT{
					Prefix:  mustNetwork(t, "10.0.0.0/24"),
					NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.2")),
					Peer:    peer,
					Source:  operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
				}

				lateUpdate := &operatorfb.FeedRIBRequestT{Name: "route0", Heartbeat: tc.heartbeat}
				if tc.unconvertible {
					// NextHop is left unset, which ToRIBRoute rejects.
					lateUpdate.Updates = []*operatorfb.UpdateT{{Route: &operatorfb.RouteT{
						Prefix: mustNetwork(t, "10.0.0.0/24"),
						Peer:   peer,
						Source: operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
					}}}
				}

				// Queue three more batches to check the read-ahead bound.
				streamA := newChannelFeedRIBStream(t.Context(), 5)
				streamB := newChannelFeedRIBStream(t.Context(), 0)

				closeStreamA := sync.OnceFunc(func() { close(streamA.updates) })
				closeStreamB := sync.OnceFunc(func() { close(streamB.updates) })
				t.Cleanup(closeStreamA)
				t.Cleanup(closeStreamB)

				var groupA, groupB errgroup.Group
				groupA.Go(func() error { return svc.FeedRIB(streamA) })
				streamA.updates <- &operatorfb.FeedRIBRequestT{Name: "route0", Updates: []*operatorfb.UpdateT{{Route: fromA}}}

				sessionA := receiveEvent(t, sessionStarted, "A's session to start")
				require.Equal(t, uint64(1), sessionA, "setup: A's session must start first")

				receiveEvent(t, routeApplied, "A's route to be applied")

				groupB.Go(func() error { return svc.FeedRIB(streamB) })
				streamB.updates <- &operatorfb.FeedRIBRequestT{Name: "route0", Updates: []*operatorfb.UpdateT{{Route: fromB}}}

				sessionB := receiveEvent(t, sessionStarted, "B's session to start")
				require.Equal(t, uint64(2), sessionB, "setup: B's session must supersede A's")

				receiveEvent(t, routeApplied, "B's route to be applied")

				// From here on, onChanged must increase by exactly one: A's own
				// stream-end epilogue.
				onChangedBefore := onChangedCount.Load()

				// A's session is already superseded by the time this reaches
				// the service, so this send is the late non-writing message
				// under test.
				streamA.updates <- lateUpdate
				for range 3 {
					streamA.updates <- &operatorfb.FeedRIBRequestT{Name: "route0", Updates: []*operatorfb.UpdateT{{Route: fromA}}}
				}
				closeStreamA()
				require.NoError(t, groupA.Wait(), "A's FeedRIB call must end cleanly despite the rejected message")

				synctest.Wait()
				require.GreaterOrEqual(t, streamA.recvCount, 2)
				require.LessOrEqual(t, streamA.recvCount, 4, "at most two messages may be read ahead")
				require.Equal(t, onChangedBefore+1, onChangedCount.Load(),
					"A's rejected message must not wake the reconcile loop itself, only its own stream-end epilogue may")

				closeStreamB()
				require.NoError(t, groupB.Wait(), "B's FeedRIB call must end cleanly")
			})
		})
	}
}

// TestInsertRoute_MalformedPrefix_InvalidArgument verifies that a prefix
// the shared type cannot decode never reaches the RIB.
//
// Every malformed shape stays on the InvalidArgument path, and a rejected
// insert leaves no RIB behind for the named config.
func TestInsertRoute_MalformedPrefix_InvalidArgument(t *testing.T) {
	nexthops := []*commonfb.IPAddressT{commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.168.1.1"))}

	testCases := []struct {
		name   string
		prefix *commonfb.IPPrefixT
	}{
		{
			name:   "missing prefix",
			prefix: nil,
		},
		{
			name:   "missing address family",
			prefix: &commonfb.IPPrefixT{},
		},
		{
			name: "both address families",
			prefix: &commonfb.IPPrefixT{
				V4: &commonfb.IPv4PrefixT{Addr: &commonfb.IPv4AddressT{}, PrefixLen: 24},
				V6: &commonfb.IPv6PrefixT{Addr: &commonfb.IPv6AddressT{}, PrefixLen: 64},
			},
		},
		{
			name: "prefix length beyond address family",
			prefix: &commonfb.IPPrefixT{
				V4: &commonfb.IPv4PrefixT{Addr: &commonfb.IPv4AddressT{Addr: 0x0a000000}, PrefixLen: 33},
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			svc := NewRouteService(neigh.NewNeighTable())

			_, err := svc.InsertRoute(t.Context(), routeRequest[operatorfb.InsertRouteRequest](&operatorfb.InsertRouteRequestT{
				Name:         "route0",
				Prefix:       testCase.prefix,
				NexthopAddrs: nexthops,
				SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC,
			}))
			require.Equal(t, codes.InvalidArgument, status.Code(err))

			_, ok := svc.ribs.Get("route0")
			require.False(t, ok, "a rejected insert must not create a RIB")
		})
	}
}

// TestInsertRoute_HostBitsAreMasked verifies that host bits below the
// prefix length are masked off before the route reaches the RIB.
//
// The route is therefore stored, and reported back, under its network
// address rather than under the address the caller sent.
func TestInsertRoute_HostBitsAreMasked(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable())

	_, err := svc.InsertRoute(t.Context(), routeRequest[operatorfb.InsertRouteRequest](&operatorfb.InsertRouteRequestT{
		Name: "route0",
		// 10.0.0.7/24 with host bits deliberately left set.
		Prefix: &commonfb.IPPrefixT{
			V4: &commonfb.IPv4PrefixT{Addr: &commonfb.IPv4AddressT{Addr: 0x0a000007}, PrefixLen: 24},
		},
		NexthopAddrs: []*commonfb.IPAddressT{commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.168.1.1"))},
		SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC,
	}))
	require.NoError(t, err)

	resp, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
	require.NoError(t, err)
	require.Equal(t, 1, fbtest.Receive(resp).RoutesLength())

	var route operatorfb.Route
	require.True(t, fbtest.Receive(resp).Routes(&route, 0))
	prefix, err := route.Prefix(nil).ToPrefix()
	require.NoError(t, err)
	require.Equal(t, netip.MustParsePrefix("10.0.0.0/24"), prefix)
}

// TestShowRoutes_ConfiguredModule_NoRIBYet_Success verifies that ShowRoutes
// returns an empty success for a module the operator declares as its own
// even before any RIB exists for it, and that answering the read does not
// create a RIB or wake the reconcile loop.
func TestShowRoutes_ConfiguredModule_NoRIBYet_Success(t *testing.T) {
	var onChangedCount int
	svc := NewRouteService(
		neigh.NewNeighTable(),
		WithRouteServiceConfiguredModules("route0"),
		WithRouteServiceOnChanged(func() { onChangedCount++ }),
	)

	resp, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(resp).RoutesLength())

	_, ok := svc.ribs.Get("route0")
	require.False(t, ok, "answering a read for a configured module must not create a RIB")
	require.Zero(t, onChangedCount, "answering a read must not wake the reconcile loop")
}

// TestLookupRoute_ConfiguredModule_NoRIBYet_Success verifies that
// LookupRoute returns an empty success for a module the operator declares
// as its own even before any RIB exists for it, and that answering the
// read does not create a RIB or wake the reconcile loop.
func TestLookupRoute_ConfiguredModule_NoRIBYet_Success(t *testing.T) {
	var onChangedCount int
	svc := NewRouteService(
		neigh.NewNeighTable(),
		WithRouteServiceConfiguredModules("route0"),
		WithRouteServiceOnChanged(func() { onChangedCount++ }),
	)

	addr := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.1"))
	resp, err := svc.LookupRoute(t.Context(), routeRequest[operatorfb.LookupRouteRequest](&operatorfb.LookupRouteRequestT{Name: "route0", IpAddr: addr}))
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(resp).RoutesLength())

	_, ok := svc.ribs.Get("route0")
	require.False(t, ok, "answering a read for a configured module must not create a RIB")
	require.Zero(t, onChangedCount, "answering a read must not wake the reconcile loop")
}

// TestShowRoutesAndLookupRoute_UndeclaredConfig_NotFound verifies that a
// name outside the configured-modules set stays NotFound even when the
// set is non-empty, distinguishing it from a declared-but-unpopulated name.
func TestShowRoutesAndLookupRoute_UndeclaredConfig_NotFound(t *testing.T) {
	svc := NewRouteService(
		neigh.NewNeighTable(),
		WithRouteServiceConfiguredModules("route0"),
	)

	_, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "other"}))
	require.Equal(t, codes.NotFound, status.Code(err))

	addr := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.1"))
	_, err = svc.LookupRoute(t.Context(), routeRequest[operatorfb.LookupRouteRequest](&operatorfb.LookupRouteRequestT{Name: "other", IpAddr: addr}))
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_RouteService_DeleteAndFlush_UnknownConfig verifies that deleting or
// flushing an undeclared config is NotFound while a declared one stays a success.
func Test_RouteService_DeleteAndFlush_UnknownConfig(t *testing.T) {
	operations := []struct {
		name string
		call func(t *testing.T, service *RouteService, config string) error
	}{
		{
			name: "DeleteRoute",
			call: func(t *testing.T, service *RouteService, config string) error {
				_, err := service.DeleteRoute(t.Context(), routeRequest[operatorfb.DeleteRouteRequest](&operatorfb.DeleteRouteRequestT{
					Name:    config,
					Prefix:  mustNetwork(t, "10.0.0.0/24"),
					DoFlush: true,
				}))
				return err
			},
		},
		{
			name: "FlushRoutes",
			call: func(t *testing.T, service *RouteService, config string) error {
				_, err := service.FlushRoutes(t.Context(), routeRequest[operatorfb.FlushRoutesRequest](&operatorfb.FlushRoutesRequestT{Name: config}))
				return err
			},
		},
	}
	cases := []struct {
		name   string
		config string
		code   codes.Code
	}{
		{name: "configured module without RIB", config: "route0", code: codes.OK},
		{name: "undeclared config", config: "other", code: codes.NotFound},
	}

	for _, operation := range operations {
		for _, tc := range cases {
			t.Run(operation.name+"/"+tc.name, func(t *testing.T) {
				var onChangedCount int
				service := NewRouteService(
					neigh.NewNeighTable(),
					WithRouteServiceConfiguredModules("route0"),
					WithRouteServiceOnChanged(func() { onChangedCount++ }),
				)

				err := operation.call(t, service, tc.config)
				require.Equal(t, tc.code, status.Code(err))

				_, ok := service.ribs.Get(tc.config)
				require.False(t, ok, "a delete or flush must not create a RIB")
				require.Zero(t, onChangedCount, "a delete or flush without a RIB must not wake the reconcile loop")
			})
		}
	}
}

// TestNewOperator_ConfiguredModuleNoRIBYet_ReadsSucceedWithoutCreatingRIB
// verifies that an Operator built by NewOperator answers ShowRoutes and
// LookupRoute for its configured module with an empty success before any
// RIB exists for it, and that neither read creates one.
func TestNewOperator_ConfiguredModuleNoRIBYet_ReadsSucceedWithoutCreatingRIB(t *testing.T) {
	cfg := DefaultConfig()
	cfg.NetlinkMonitor.Disabled = true

	op, err := NewOperator(cfg)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, op.Close())
	}()

	moduleName := cfg.Function.Module.Unwrap()

	showResp, err := op.routeSvc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: moduleName}))
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(showResp).RoutesLength())

	addr := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.1"))
	lookupResp, err := op.routeSvc.LookupRoute(t.Context(), routeRequest[operatorfb.LookupRouteRequest](&operatorfb.LookupRouteRequestT{Name: moduleName, IpAddr: addr}))
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(lookupResp).RoutesLength())

	_, ok := op.routeSvc.ribs.Get(moduleName)
	require.False(t, ok, "answering reads for the configured module must not create a RIB")
}

// TestListConfigs_ConfiguredModule_ReportedOnceBeforeAndAfterRIB verifies
// that a configured module name appears in ListConfigs before its RIB is
// created, still appears exactly once after the RIB is created, and that
// the full result is always lexicographically sorted regardless of the
// order configs and RIBs were added in.
func TestListConfigs_ConfiguredModule_ReportedOnceBeforeAndAfterRIB(t *testing.T) {
	svc := NewRouteService(
		neigh.NewNeighTable(),
		WithRouteServiceConfiguredModules("route0"),
	)

	resp, err := svc.ListConfigs(t.Context(), routeRequest[operatorfb.ListConfigsRequest](&operatorfb.ListConfigsRequestT{}))
	require.NoError(t, err)
	require.Equal(t, []string{"route0"}, fbtest.Receive(resp).UnPack().Configs)

	svc.getOrCreateRib("route0")
	svc.getOrCreateRib("route2")
	svc.getOrCreateRib("route1")

	resp, err = svc.ListConfigs(t.Context(), routeRequest[operatorfb.ListConfigsRequest](&operatorfb.ListConfigsRequestT{}))
	require.NoError(t, err)
	require.Equal(t, []string{"route0", "route1", "route2"}, fbtest.Receive(resp).UnPack().Configs)
}

// Test_RouteService_FeedRIB_IdleBirdImportReplaysAfterTransportRestart
// verifies that an idle BIRD import replays its table into the RIB after the
// route operator's gRPC server restarts: the replayed route stays, the route
// withdrawn during the outage leaves exactly one RIB TTL after the old
// session ended and the bird-session scope returns to READY.
func Test_RouteService_FeedRIB_IdleBirdImportReplaysAfterTransportRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kept := netip.MustParsePrefix("2001:db8:1::/48")
		withdrawn := netip.MustParsePrefix("2001:db8:2::/48")
		network := memnet.NewNetwork()
		// BIRD exports both routes to the first connection; the second one
		// was withdrawn by the time the import reconnects.
		serveBIRDExportSocket(t, network.Listen("bird.sock"), func(idx int) []netip.Prefix {
			if idx == 0 {
				return []netip.Prefix{kept, withdrawn}
			}
			return []netip.Prefix{kept}
		})

		store := newRIBStore()
		tracker := readiness.NewTracker(specs("bird-session", "rib"))
		sessions := newBirdRIBReadiness(ReadinessConfig{
			RateThreshold:   1000,
			StabilityWindow: 50 * time.Millisecond,
			SampleInterval:  20 * time.Millisecond,
			ReconnectGrace:  time.Minute,
		}, store, "route0", tracker)
		svc := NewRouteService(neigh.NewNeighTable(),
			WithRouteServiceRIBStore(store),
			WithRouteServiceRIBTTL(DefaultRIBTTL),
			WithRouteServiceOnRIBSessionStart(sessions.OnSessionStart),
			WithRouteServiceOnRIBUpdate(sessions.OnUpdate),
			WithRouteServiceOnRIBSessionEnd(sessions.OnSessionEnd),
		)
		t.Cleanup(func() { require.NoError(t, svc.Close()) })

		server := serveFeedRIB(t, network.Listen("route-operator"), svc)

		adapter := birdadapter.NewAdapterService("passthrough:///route-operator",
			birdadapter.WithRouteOperatorDialOptions(
				grpc.WithContextDialer(network.Dial),
				// The zstd codec pools its decoders process-wide, and a
				// decoder made in one bubble must never run in another.
				grpc.WithDefaultCallOptions(grpc.UseCompressor(encoding.Identity)),
			),
			birdadapter.WithBIRDDialer(network.Dial),
		)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
			defer cancel()
			require.NoError(t, adapter.Close(ctx))
		})
		request := adapterfb.NewSetupConfigRequest("route0", &adapterfb.ImportConfigT{
			Sockets:       []string{"bird.sock"},
			DumpThreshold: 1,
		})
		_, err := adapter.SetupConfig(t.Context(), fbtest.Receive(request))
		require.NoError(t, err)

		birdSessionState := func() readinessfb.State {
			return requireScope(t, tracker, "bird-session").State
		}
		synctest.Wait()
		require.Equal(t, []netip.Prefix{kept, withdrawn}, ribPrefixes(store, "route0"))
		require.Equal(t, readinessfb.StateSTATE_READY, birdSessionState())

		server.Stop()
		synctest.Wait()
		sessionEnded := time.Now()
		require.NotEqual(t, readinessfb.StateSTATE_READY, birdSessionState())
		serveFeedRIB(t, network.Listen("route-operator"), svc)

		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.Equal(t, readinessfb.StateSTATE_READY, birdSessionState(),
			"the idle import did not start a new session within five seconds",
		)
		time.Sleep(time.Until(sessionEnded.Add(DefaultRIBTTL)) - time.Nanosecond)
		synctest.Wait()
		require.Equal(t, []netip.Prefix{kept, withdrawn}, ribPrefixes(store, "route0"),
			"the withdrawn route must stay until the RIB TTL",
		)
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Equal(t, []netip.Prefix{kept}, ribPrefixes(store, "route0"),
			"the RIB must hold the replayed route and lose the withdrawn one after the TTL",
		)
	})
}

// receiveEvent waits for the next value on events for at most an hour of
// fake time, failing with what it awaited.
func receiveEvent[T any](t *testing.T, events <-chan T, awaited string) T {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(time.Hour):
		t.Fatalf("timed out waiting for %s", awaited)
		var zero T
		return zero
	}
}

// serveFeedRIB serves svc on listener until the test ends and returns the
// gRPC server, so the test may stop it earlier.
func serveFeedRIB(t *testing.T, listener net.Listener, svc *RouteService) *grpc.Server {
	t.Helper()
	server := grpc.NewServer()
	operatorfb.RegisterRouteServiceServer(server, svc)
	var workers errgroup.Group
	workers.Go(func() error { return server.Serve(listener) })
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, workers.Wait())
	})
	return server
}

// ribPrefixes returns the sorted prefixes the named RIB holds routes for.
func ribPrefixes(store *RIBStore, name string) []netip.Prefix {
	ribRef, ok := store.Get(name)
	if !ok {
		return nil
	}
	var prefixes []netip.Prefix
	dump := ribRef.DumpRoutes()
	for bits := range dump {
		for prefix, routes := range dump[bits] {
			if len(routes.Routes) > 0 {
				prefixes = append(prefixes, prefix)
			}
		}
	}
	slices.SortFunc(prefixes, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	return prefixes
}

// serveBIRDExportSocket serves a BIRD export socket on listener that
// announces the prefixes routes gives for each accepted connection's ordinal
// via 2001:db8::1, then stays quiet until the test ends.
//
// Every prefix must be a /48 under 2001:db8::/32.
func serveBIRDExportSocket(t *testing.T, listener net.Listener, routes func(idx int) []netip.Prefix) {
	t.Helper()
	var workers errgroup.Group
	workers.Go(func() error {
		for idx := 0; ; idx++ {
			connection, err := listener.Accept()
			if err != nil {
				return nil
			}
			workers.Go(func() error {
				defer connection.Close()
				stop := context.AfterFunc(t.Context(), func() { _ = connection.Close() })
				defer stop()
				for _, prefix := range routes(idx) {
					if _, err := connection.Write(birdExportChunk(prefix)); err != nil {
						return err
					}
				}
				_, _ = io.Copy(io.Discard, connection)
				return nil
			})
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		require.NoError(t, workers.Wait())
	})
}

// birdExportChunk returns a BIRD export chunk announcing the /48 prefix via
// 2001:db8::1.
//
// BIRD lays every 32-bit word of an address out in host byte order.
func birdExportChunk(prefix netip.Prefix) []byte {
	addr := prefix.Addr().As16()
	update := []byte{
		0: 92,
		4: 2, 5: 48, 6: 20,
		8: addr[3], 9: addr[2], 10: addr[1], 11: addr[0],
		12: addr[7], 13: addr[6], 14: addr[5], 15: addr[4],
		44: 1,
		68: 24,
		72: 3, 73: 4, 76: 16,
		80: 0xb8, 81: 0x0d, 82: 1, 83: 0x20,
		92: 1, 95: 0,
	}
	binary.LittleEndian.PutUint32(update[:4], uint32(len(update)-4))
	return update
}

// mplsUpdate returns a FeedRIB update announcing the prefix through the
// nexthop as a VPN route under RD 1 with one label.
func mplsUpdate(t *testing.T, prefix string, nexthop string, label uint32) *operatorfb.FeedRIBRequestT {
	t.Helper()

	return &operatorfb.FeedRIBRequestT{
		Name: "route0",
		Updates: []*operatorfb.UpdateT{{
			Route: &operatorfb.RouteT{
				Prefix:             mustNetwork(t, prefix),
				NextHop:            commonfb.NewIPAddressFromAddr(netip.MustParseAddr(nexthop)),
				Peer:               commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
				RouteDistinguisher: 1,
				Source:             operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
				MplsLabelStack:     []uint32{label},
			},
		}},
	}
}

// mplsPrefixes returns the prefixes of the best routes the MPLS RIB of
// route0 holds.
func mplsPrefixes(t *testing.T, svc *RouteService) []netip.Prefix {
	t.Helper()

	mplsRib, ok := svc.mplsRIBs.Get("route0")
	require.True(t, ok)
	prefixes := []netip.Prefix{}
	for _, route := range mplsRib.Best() {
		prefixes = append(prefixes, route.Prefix)
	}
	return prefixes
}

// Test_RouteService_FeedRIB_VPNRoutesGoToMPLSRIB verifies that a route with
// a route distinguisher lands in the MPLS RIB of the stream's name, with its
// label and RD, and stays out of the L3 RIB and its readiness count, while
// a plain route of the same stream lands in the L3 RIB.
func Test_RouteService_FeedRIB_VPNRoutesGoToMPLSRIB(t *testing.T) {
	updates := 0
	svc := NewRouteService(neigh.NewNeighTable(),
		WithRouteServiceOnRIBUpdate(func(n int) { updates += n }),
	)

	stream := &feedRIBTestStream{ctx: t.Context(), updates: []*operatorfb.FeedRIBRequestT{
		mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100),
		{
			Name: "route0",
			Updates: []*operatorfb.UpdateT{{
				Route: &operatorfb.RouteT{
					Prefix:  mustNetwork(t, "10.1.0.0/24"),
					NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.2")),
					Peer:    commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
				},
			}},
		},
	}}
	require.NoError(t, svc.FeedRIB(stream))

	mplsRib, ok := svc.mplsRIBs.Get("route0")
	require.True(t, ok)
	best := mplsRib.Best()
	require.Len(t, best, 1)
	require.Equal(t, netip.MustParsePrefix("10.0.0.0/24"), best[0].Prefix)
	require.Equal(t, []uint32{100}, best[0].MplsLabelStack)
	require.Equal(t, uint64(1), best[0].RD)

	response, err := svc.ShowRoutes(t.Context(), routeRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
	require.NoError(t, err)
	require.Equal(t, 1, fbtest.Receive(response).RoutesLength(), "the VPN route must stay out of the L3 RIB")
	var route operatorfb.Route
	require.True(t, fbtest.Receive(response).Routes(&route, 0))
	prefix, err := route.Prefix(nil).ToPrefix()
	require.NoError(t, err)
	require.Equal(t, netip.MustParsePrefix("10.1.0.0/24"), prefix)
	require.Equal(t, 1, updates, "only the L3 route counts towards the RIB readiness")
}

// Test_RouteService_FeedRIB_FlushReportsOnlyChangedKind verifies that a
// flush reports an L3 change only after an L3 route and an MPLS change
// only after a VPN route, while the end of the stream reports both.
func Test_RouteService_FeedRIB_FlushReportsOnlyChangedKind(t *testing.T) {
	flush := &operatorfb.FeedRIBRequestT{Name: "route0"}
	l3Update := func() *operatorfb.FeedRIBRequestT {
		return &operatorfb.FeedRIBRequestT{
			Name: "route0",
			Updates: []*operatorfb.UpdateT{{
				Route: &operatorfb.RouteT{
					Prefix:  mustNetwork(t, "10.1.0.0/24"),
					NextHop: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.2")),
					Peer:    commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
				},
			}},
		}
	}

	cases := []struct {
		name        string
		updates     []*operatorfb.FeedRIBRequestT
		l3Changes   int
		mplsChanges int
	}{
		{
			name:        "bare flush reports nothing before the stream ends",
			updates:     []*operatorfb.FeedRIBRequestT{flush},
			l3Changes:   1,
			mplsChanges: 1,
		},
		{
			name:        "L3 batch reports an L3 change only",
			updates:     []*operatorfb.FeedRIBRequestT{l3Update(), flush},
			l3Changes:   2,
			mplsChanges: 1,
		},
		{
			name:        "VPN batch reports an MPLS change only",
			updates:     []*operatorfb.FeedRIBRequestT{mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100), flush},
			l3Changes:   1,
			mplsChanges: 2,
		},
		{
			name: "mixed batch reports both changes",
			updates: []*operatorfb.FeedRIBRequestT{
				l3Update(),
				mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100),
				flush,
			},
			l3Changes:   2,
			mplsChanges: 2,
		},
		{
			name: "second flush reports only the batch after the first",
			updates: []*operatorfb.FeedRIBRequestT{
				l3Update(),
				flush,
				mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100),
				flush,
			},
			l3Changes:   2,
			mplsChanges: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l3Changes := 0
			mplsChanges := 0
			svc := NewRouteService(neigh.NewNeighTable(),
				WithRouteServiceOnChanged(func() { l3Changes++ }),
				WithRouteServiceOnMPLSChanged(func() { mplsChanges++ }),
			)
			defer func() {
				require.NoError(t, svc.Close())
			}()

			require.NoError(t, svc.FeedRIB(&feedRIBTestStream{ctx: t.Context(), updates: tc.updates}))
			require.Equal(t, tc.l3Changes, l3Changes, "L3 changes, the end of the stream included")
			require.Equal(t, tc.mplsChanges, mplsChanges, "MPLS changes, the end of the stream included")
		})
	}
}

// Test_RouteService_FeedRIB_VPNLabelOutOfRangeWithdraws verifies that a VPN
// route whose label the dataplane cannot carry withdraws the route it
// replaces instead of entering the MPLS RIB.
func Test_RouteService_FeedRIB_VPNLabelOutOfRangeWithdraws(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable())

	stream := &feedRIBTestStream{ctx: t.Context(), updates: []*operatorfb.FeedRIBRequestT{
		mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100),
		mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 1<<20),
	}}
	require.NoError(t, svc.FeedRIB(stream))

	require.Empty(t, mplsPrefixes(t, svc))
}

// Test_RouteService_FeedRIB_SupersededSessionVPNRouteRejected verifies that
// a newer stream supersedes the MPLS session of an older one too, whose next
// VPN route is refused and ends it, while the newer stream keeps writing.
func Test_RouteService_FeedRIB_SupersededSessionVPNRouteRejected(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable(), WithRouteServiceRIBTTL(time.Hour))
	t.Cleanup(func() { require.NoError(t, svc.Close()) })

	older := newChannelFeedRIBStream(t.Context(), 2)
	var workers errgroup.Group
	workers.Go(func() error {
		return svc.FeedRIB(older)
	})
	older.updates <- mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100)
	require.Eventually(t, func() bool {
		mplsRib, ok := svc.mplsRIBs.Get("route0")
		return ok && len(mplsRib.Best()) == 1
	}, time.Second, time.Millisecond)

	newer := &feedRIBTestStream{ctx: t.Context(), updates: []*operatorfb.FeedRIBRequestT{
		mplsUpdate(t, "10.1.0.0/24", "192.0.2.2", 200),
	}}
	require.NoError(t, svc.FeedRIB(newer))

	older.updates <- mplsUpdate(t, "10.2.0.0/24", "192.0.2.3", 300)
	close(older.updates)
	require.NoError(t, workers.Wait())

	require.ElementsMatch(t, []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/24"),
		netip.MustParsePrefix("10.1.0.0/24"),
	}, mplsPrefixes(t, svc), "the superseded stream's VPN route must not land")
}

// Test_RouteService_FeedRIB_EndedSessionVPNRoutesCleanedUp verifies that the
// VPN routes of a stream go once its session has ended and the TTL passed.
func Test_RouteService_FeedRIB_EndedSessionVPNRoutesCleanedUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := NewRouteService(neigh.NewNeighTable(), WithRouteServiceRIBTTL(time.Minute))
		t.Cleanup(func() { require.NoError(t, svc.Close()) })

		stream := &feedRIBTestStream{ctx: t.Context(), updates: []*operatorfb.FeedRIBRequestT{
			mplsUpdate(t, "10.0.0.0/24", "192.0.2.1", 100),
		}}
		require.NoError(t, svc.FeedRIB(stream))
		require.Len(t, mplsPrefixes(t, svc), 1)

		time.Sleep(time.Minute + time.Second)
		synctest.Wait()

		require.Empty(t, mplsPrefixes(t, svc))
	})
}

// Test_RouteService_NewSessions_SameOwnerForBothRIBs verifies that streams
// starting at once leave the newest L3 session and the newest MPLS session
// to one stream.
func Test_RouteService_NewSessions_SameOwnerForBothRIBs(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable())
	ribRef := svc.getOrCreateRib("route0")
	mplsRef := svc.mplsRIBs.GetOrCreate("route0")

	const streams = 64
	sessions := make([][2]uint64, streams)
	var wg errgroup.Group
	for idx := range streams {
		wg.Go(func() error {
			sessions[idx][0], sessions[idx][1] = svc.newSessions(ribRef, mplsRef)
			return nil
		})
	}
	require.NoError(t, wg.Wait())

	for _, session := range sessions {
		require.Equal(t, ribRef.IsActive(session[0]), mplsRef.IsActive(session[1]),
			"the stream owning one RIB must own the other",
		)
	}
}

// vpnPath returns a BIRD VPN path to the prefix through the nexthop with one
// label, as the peer announces it under RD 1.
func vpnPath(prefix string, nexthop string, peer string, label uint32) rib.Route {
	return rib.Route{
		Prefix:         netip.MustParsePrefix(prefix),
		NextHop:        netip.MustParseAddr(nexthop),
		Peer:           netip.MustParseAddr(peer),
		RD:             1,
		SourceID:       rib.RouteSourceBird,
		MplsLabelStack: []uint32{label},
	}
}

// feedMPLSPaths stores the paths in the MPLS RIB of route0 under one active
// feed session.
func feedMPLSPaths(t *testing.T, svc *RouteService, paths ...rib.Route) {
	t.Helper()

	holder := svc.mplsRIBs.GetOrCreate("route0")
	require.True(t, holder.Update(holder.NewSession(), paths...))
}

// Test_RouteService_MPLSRoutes_UnknownConfig verifies that a missing MPLS RIB
// is NotFound for an unknown name and empty for the configured one, and that
// a read creates no RIB.
func Test_RouteService_MPLSRoutes_UnknownConfig(t *testing.T) {
	cases := []struct {
		name     string
		config   string
		expected codes.Code
	}{
		{name: "unknown config", config: "unknown", expected: codes.NotFound},
		{name: "configured module", config: "route0", expected: codes.OK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewRouteService(neigh.NewNeighTable(), WithRouteServiceConfiguredModules("route0"))
			ctx := t.Context()

			count, err := svc.CountMPLSRoutes(ctx, routeRequest[operatorfb.CountMPLSRoutesRequest](&operatorfb.CountMPLSRoutesRequestT{Name: tc.config}))
			require.Equal(t, tc.expected, status.Code(err))
			if err == nil {
				require.Zero(t, fbtest.Receive(count).Prefixes())
			}

			lookup, err := svc.LookupMPLSRoute(ctx, routeRequest[operatorfb.LookupMPLSRouteRequest](&operatorfb.LookupMPLSRouteRequestT{
				Name:   tc.config,
				IpAddr: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.1")),
			}))
			require.Equal(t, tc.expected, status.Code(err))
			if err == nil {
				require.Zero(t, fbtest.Receive(lookup).RoutesLength())
			}

			_, ok := svc.mplsRIBs.Get(tc.config)
			require.False(t, ok, "a read must not create the MPLS RIB")
		})
	}
}

// Test_RouteService_CountMPLSRoutes_FamilyFilter verifies that the count
// reports prefixes, published tunnels and routes per source of the selected
// family only.
func Test_RouteService_CountMPLSRoutes_FamilyFilter(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable(), WithRouteServiceConfiguredModules("route0"))
	feedMPLSPaths(t, svc,
		vpnPath("10.0.0.0/24", "192.0.2.1", "198.51.100.1", 100),
		vpnPath("10.0.0.0/24", "192.0.2.2", "198.51.100.2", 200),
		vpnPath("2001:db8:1::/48", "2001:db8::1", "198.51.100.1", 300),
	)

	cases := []struct {
		name     string
		request  *operatorfb.CountMPLSRoutesRequestT
		expected *operatorfb.CountMPLSRoutesResponseT
	}{
		{
			name:    "no filter",
			request: &operatorfb.CountMPLSRoutesRequestT{Name: "route0"},
			expected: &operatorfb.CountMPLSRoutesResponseT{
				Prefixes:  2,
				Published: 3,
				Sources: []*operatorfb.MPLSSourceCountT{
					{Source: operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD, Routes: 3},
				},
			},
		},
		{
			name:    "IPv6 only",
			request: &operatorfb.CountMPLSRoutesRequestT{Name: "route0", Ipv6Only: true},
			expected: &operatorfb.CountMPLSRoutesResponseT{
				Prefixes:  1,
				Published: 1,
				Sources: []*operatorfb.MPLSSourceCountT{
					{Source: operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD, Routes: 1},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response, err := svc.CountMPLSRoutes(t.Context(), routeRequest[operatorfb.CountMPLSRoutesRequest](tc.request))
			require.NoError(t, err)
			require.Equal(t, tc.expected, fbtest.Receive(response).UnPack())
		})
	}
}

// Test_RouteService_LookupMPLSRoute_LongestMatch verifies the longest match
// and an empty answer for an uncovered address.
func Test_RouteService_LookupMPLSRoute_LongestMatch(t *testing.T) {
	svc := NewRouteService(neigh.NewNeighTable(), WithRouteServiceConfiguredModules("route0"))
	feedMPLSPaths(t, svc,
		vpnPath("10.0.0.0/8", "192.0.2.1", "198.51.100.1", 100),
		vpnPath("10.1.0.0/16", "192.0.2.2", "198.51.100.1", 200),
	)

	response, err := svc.LookupMPLSRoute(t.Context(), routeRequest[operatorfb.LookupMPLSRouteRequest](&operatorfb.LookupMPLSRouteRequestT{
		Name:   "route0",
		IpAddr: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.1.2.3")),
	}))
	require.NoError(t, err)
	prefix, err := fbtest.Receive(response).Prefix(nil).ToPrefix()
	require.NoError(t, err)
	require.Equal(t, netip.MustParsePrefix("10.1.0.0/16"), prefix)
	require.Equal(t, 1, fbtest.Receive(response).RoutesLength())
	route := fbtest.Receive(response).UnPack().Routes[0].Route
	require.Equal(t, []uint32{200}, route.MplsLabelStack)
	require.True(t, route.IsBest)

	response, err = svc.LookupMPLSRoute(t.Context(), routeRequest[operatorfb.LookupMPLSRouteRequest](&operatorfb.LookupMPLSRouteRequestT{
		Name:   "route0",
		IpAddr: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
	}))
	require.NoError(t, err)
	require.Nil(t, fbtest.Receive(response).Prefix(nil))
	require.Zero(t, fbtest.Receive(response).RoutesLength())
}

// Test_RouteService_LookupMPLSRoute_Weight verifies that a lookup reports the
// tunnel weight the configured weight community selects, and 1 without one.
func Test_RouteService_LookupMPLSRoute_Weight(t *testing.T) {
	path := vpnPath("10.0.0.0/8", "192.0.2.1", "198.51.100.1", 100)
	path.LargeCommunities = []rib.LargeCommunity{
		{GlobalAdministrator: 13238, LocalDataPart1: 1, LocalDataPart2: 5},
		{GlobalAdministrator: 65000, LocalDataPart1: 7, LocalDataPart2: 3},
	}

	cases := []struct {
		name     string
		options  []RouteServiceOption
		expected uint64
	}{
		{name: "no weight community", expected: 1},
		{
			name: "configured weight community",
			options: []RouteServiceOption{
				WithRouteServiceWeightCommunity(rib.WeightCommunity{GlobalAdministrator: 65000, LocalDataPart1: 7}),
			},
			expected: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := append([]RouteServiceOption{WithRouteServiceConfiguredModules("route0")}, tc.options...)
			svc := NewRouteService(neigh.NewNeighTable(), options...)
			feedMPLSPaths(t, svc, path)

			response, err := svc.LookupMPLSRoute(t.Context(), routeRequest[operatorfb.LookupMPLSRouteRequest](&operatorfb.LookupMPLSRouteRequestT{
				Name:   "route0",
				IpAddr: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.1.2.3")),
			}))
			require.NoError(t, err)
			require.Equal(t, 1, fbtest.Receive(response).RoutesLength())
			require.Equal(t, tc.expected, fbtest.Receive(response).UnPack().Routes[0].Weight)
		})
	}
}
