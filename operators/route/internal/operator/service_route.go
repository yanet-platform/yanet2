package operator

import (
	"context"
	"io"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

var (
	routeInserted = operatorReply[operatorfb.InsertRouteResponse](&operatorfb.InsertRouteResponseT{})
	routeDeleted  = operatorReply[operatorfb.DeleteRouteResponse](&operatorfb.DeleteRouteResponseT{})
	routesFlushed = operatorReply[operatorfb.FlushRoutesResponse](&operatorfb.FlushRoutesResponseT{})
	feedSummary   = operatorReply[operatorfb.UpdateSummary](&operatorfb.UpdateSummaryT{})
)

// RouteService implements the operator-owned RouteService surface.
//
// Mutation RPCs update the RIB held in this process, and a flush or the end
// of a feed session reports the change. The desired state is rebuilt from
// the RIB on such a report, and within a reconcile interval after an
// unreported change; the gateways get FIBs built from it.
type RouteService struct {
	operatorfb.UnimplementedRouteServiceServer

	ribs       *RIBStore
	mplsRIBs   *MPLSRIBStore
	neighTable *neigh.NeighTable
	sessionMu  sync.Mutex

	ribTTL            time.Duration
	quitCh            chan bool
	onChanged         func()
	onMPLSChanged     func()
	onRIBSessionStart func(name string, sessionID uint64)
	onRIBUpdate       func(n int)
	onRIBSessionEnd   func(name string, sessionID uint64)

	// configuredModules holds the module config names the operator itself
	// manages.
	//
	// It is built once in NewRouteService and never mutated afterwards, so
	// reads need no lock.
	configuredModules map[string]struct{}

	// weightCommunity selects the tunnel weight an MPLS lookup reports, the
	// one the operator publishes.
	weightCommunity rib.WeightCommunity

	log *zap.Logger
}

// NewRouteService constructs a RouteService bound to the supplied
// neighbour table.
func NewRouteService(
	neighTable *neigh.NeighTable,
	options ...RouteServiceOption,
) *RouteService {
	opts := newRouteServiceOptions()
	for _, o := range options {
		o(opts)
	}

	configuredModules := make(map[string]struct{}, len(opts.ConfiguredModules))
	for _, name := range opts.ConfiguredModules {
		configuredModules[name] = struct{}{}
	}

	return &RouteService{
		ribs:              opts.RIBs,
		mplsRIBs:          opts.MPLSRIBs,
		neighTable:        neighTable,
		ribTTL:            opts.RIBTTL,
		quitCh:            make(chan bool),
		onChanged:         opts.OnChanged,
		onMPLSChanged:     opts.OnMPLSChanged,
		onRIBSessionStart: opts.OnRIBSessionStart,
		onRIBUpdate:       opts.OnRIBUpdate,
		onRIBSessionEnd:   opts.OnRIBSessionEnd,
		configuredModules: configuredModules,
		weightCommunity:   opts.WeightCommunity,
		log:               opts.Log,
	}
}

// Close releases resources owned by the service. It is safe to call
// concurrently with in-flight RPCs.
func (m *RouteService) Close() error {
	close(m.quitCh)
	return nil
}

// Configs returns the config names the operator can answer reads for.
//
// The result is the union of RIB-backed config names and configured
// module names, deduplicated and sorted for a deterministic listing.
func (m *RouteService) Configs() []string {
	seen := map[string]struct{}{}
	for _, name := range m.ribs.Configs() {
		seen[name] = struct{}{}
	}
	maps.Copy(seen, m.configuredModules)

	return slices.Sorted(maps.Keys(seen))
}

// isConfigured reports whether name is a module config the operator itself
// manages, regardless of whether a RIB has been created for it yet.
func (m *RouteService) isConfigured(name string) bool {
	_, ok := m.configuredModules[name]
	return ok
}

// ListConfigs returns the config names the operator can answer reads for.
//
// See Configs for what that set contains.
func (m *RouteService) ListConfigs(
	ctx context.Context,
	req *operatorfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[operatorfb.ListConfigsResponse], error) {
	return operatorReply[operatorfb.ListConfigsResponse](&operatorfb.ListConfigsResponseT{Configs: m.Configs()}), nil
}

// Snapshot returns a snapshot of all RIBs keyed by config name.
func (m *RouteService) Snapshot() map[string]*rib.RIB {
	return m.ribs.Snapshot()
}

func (m *RouteService) ShowRoutes(
	ctx context.Context,
	req *operatorfb.ShowRoutesRequest,
) (*xgrpc.FlatBuffer[operatorfb.ShowRoutesResponse], error) {
	name := string(req.Name())
	holder, ok := m.getRib(name)
	if !ok {
		if m.isConfigured(name) {
			return operatorReply[operatorfb.ShowRoutesResponse](&operatorfb.ShowRoutesResponseT{}), nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}
	ribDump := holder.DumpRoutes()

	builder := flatbuffers.NewBuilder(0)
	var offsets []flatbuffers.UOffsetT

	for prefixLen := range ribDump {
		for prefix, routesList := range ribDump[prefixLen] {
			if len(routesList.Routes) == 0 {
				continue
			}

			if req.Ipv4Only() && !prefix.Addr().Is4() {
				continue
			}
			if req.Ipv6Only() && !prefix.Addr().Is6() {
				continue
			}

			bestMask := routesList.BestPerSourceMask()
			for idx := range routesList.Routes {
				route, err := operatorfb.PutRIBRoute(builder, &routesList.Routes[idx], bestMask[idx])
				if err != nil {
					return nil, status.Errorf(codes.Internal, "failed to convert route: %v", err)
				}
				offsets = append(offsets, route)
			}
		}
	}

	routes := builder.CreateVectorOfTables(offsets)
	operatorfb.ShowRoutesResponseStart(builder)
	operatorfb.ShowRoutesResponseAddRoutes(builder, routes)
	builder.Finish(operatorfb.ShowRoutesResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[operatorfb.ShowRoutesResponse](builder), nil
}

func (m *RouteService) LookupRoute(
	ctx context.Context,
	req *operatorfb.LookupRouteRequest,
) (*xgrpc.FlatBuffer[operatorfb.LookupRouteResponse], error) {
	name := string(req.Name())
	addr, err := req.IpAddr(nil).ToAddr()
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid ip_addr: %v", err)
	}

	holder, ok := m.getRib(name)
	if !ok {
		if m.isConfigured(name) {
			return operatorReply[operatorfb.LookupRouteResponse](&operatorfb.LookupRouteResponseT{}), nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	prefix, routes, ok := holder.LongestMatch(addr)
	if !ok {
		return operatorReply[operatorfb.LookupRouteResponse](&operatorfb.LookupRouteResponseT{}), nil
	}

	builder := flatbuffers.NewBuilder(0)
	matched, err := commonfb.PutIPPrefix(builder, prefix)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to convert matched prefix %q: %v", prefix, err)
	}

	offsets := make([]flatbuffers.UOffsetT, 0, len(routes.Routes))

	bestMask := routes.BestPerSourceMask()
	for idx := range routes.Routes {
		route, err := operatorfb.PutRIBRoute(builder, &routes.Routes[idx], bestMask[idx])
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to convert route: %v", err)
		}
		offsets = append(offsets, route)
	}

	entries := builder.CreateVectorOfTables(offsets)
	operatorfb.LookupRouteResponseStart(builder)
	operatorfb.LookupRouteResponseAddPrefix(builder, matched)
	operatorfb.LookupRouteResponseAddRoutes(builder, entries)
	builder.Finish(operatorfb.LookupRouteResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[operatorfb.LookupRouteResponse](builder), nil
}

// Decode every next hop before applying any part of a mutation.
func routeNexthops(count int, at func(*commonfb.IPAddress, int) bool) ([]netip.Addr, error) {
	nexthops := make([]netip.Addr, count)
	var wire commonfb.IPAddress
	for idx := range nexthops {
		at(&wire, idx)
		address, err := wire.ToAddr()
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid nexthop_addrs[%d]: %v", idx, err)
		}
		nexthops[idx] = address
	}
	return nexthops, nil
}

func (m *RouteService) InsertRoute(
	ctx context.Context,
	req *operatorfb.InsertRouteRequest,
) (*xgrpc.FlatBuffer[operatorfb.InsertRouteResponse], error) {
	name := string(req.Name())
	prefix, err := req.Prefix(nil).ToPrefix()
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid prefix: %v", err)
	}

	nexthops, err := routeNexthops(req.NexthopAddrsLength(), req.NexthopAddrs)
	if err != nil {
		return nil, err
	}
	sourceID := rib.RouteSourceID(req.SourceId())
	holder := m.getOrCreateRib(name)

	for _, nexthopAddr := range nexthops {
		if err := holder.AddUnicastRoute(prefix, nexthopAddr, sourceID); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to add unicast route: %v", err)
		}
	}

	// Wake the reconcile loop only when the caller explicitly asks for a
	// flush — otherwise the RIB mutation is buffered until a later flush.
	if req.DoFlush() {
		m.onChanged()
	}

	return routeInserted, nil
}

func (m *RouteService) DeleteRoute(
	ctx context.Context,
	req *operatorfb.DeleteRouteRequest,
) (*xgrpc.FlatBuffer[operatorfb.DeleteRouteResponse], error) {
	name := string(req.Name())
	prefix, err := req.Prefix(nil).ToPrefix()
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid prefix: %v", err)
	}

	nexthops, err := routeNexthops(req.NexthopAddrsLength(), req.NexthopAddrs)
	if err != nil {
		return nil, err
	}
	sourceID := rib.RouteSourceID(req.SourceId())
	holder, ok := m.getRib(name)
	if !ok {
		if m.isConfigured(name) {
			return routeDeleted, nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	for _, nexthopAddr := range nexthops {
		if err := holder.RemoveUnicastRoute(prefix, nexthopAddr, sourceID); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to remove unicast route: %v", err)
		}
	}

	// Wake the reconcile loop only when the caller explicitly asks for a
	// flush — otherwise the RIB mutation is buffered until a later flush.
	if req.DoFlush() {
		m.onChanged()
	}

	return routeDeleted, nil
}

func (m *RouteService) FlushRoutes(
	ctx context.Context,
	req *operatorfb.FlushRoutesRequest,
) (*xgrpc.FlatBuffer[operatorfb.FlushRoutesResponse], error) {
	name := string(req.Name())
	if _, ok := m.getRib(name); !ok {
		if m.isConfigured(name) {
			return routesFlushed, nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	m.onChanged()

	return routesFlushed, nil
}

// CountMPLSRoutes counts the prefixes and paths of the named MPLS RIB.
func (m *RouteService) CountMPLSRoutes(
	ctx context.Context,
	req *operatorfb.CountMPLSRoutesRequest,
) (*xgrpc.FlatBuffer[operatorfb.CountMPLSRoutesResponse], error) {
	name := string(req.Name())
	holder, ok := m.mplsRIBs.Get(name)
	if !ok {
		if m.isConfigured(name) {
			return operatorReply[operatorfb.CountMPLSRoutesResponse](&operatorfb.CountMPLSRoutesResponseT{}), nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	count := holder.Count(!req.Ipv6Only(), !req.Ipv4Only())

	response := &operatorfb.CountMPLSRoutesResponseT{
		Prefixes:  uint64(count.Prefixes),
		Published: uint64(count.Published),
	}
	for _, source := range slices.Sorted(maps.Keys(count.Routes)) {
		response.Sources = append(response.Sources, &operatorfb.MPLSSourceCountT{
			Source: operatorfb.RouteSourceID(source),
			Routes: uint64(count.Routes[source]),
		})
	}

	return operatorReply[operatorfb.CountMPLSRoutesResponse](response), nil
}

// LookupMPLSRoute returns the paths of the longest prefix of the named MPLS
// RIB that covers the address.
func (m *RouteService) LookupMPLSRoute(
	ctx context.Context,
	req *operatorfb.LookupMPLSRouteRequest,
) (*xgrpc.FlatBuffer[operatorfb.LookupMPLSRouteResponse], error) {
	name := string(req.Name())
	addr, err := req.IpAddr(nil).ToAddr()
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid ip_addr: %v", err)
	}

	holder, ok := m.mplsRIBs.Get(name)
	if !ok {
		if m.isConfigured(name) {
			return operatorReply[operatorfb.LookupMPLSRouteResponse](&operatorfb.LookupMPLSRouteResponseT{}), nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	prefix, paths, ok := holder.LongestMatch(addr)
	if !ok {
		return operatorReply[operatorfb.LookupMPLSRouteResponse](&operatorfb.LookupMPLSRouteResponseT{}), nil
	}

	builder := flatbuffers.NewBuilder(0)
	matched, err := commonfb.PutIPPrefix(builder, prefix)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to convert matched prefix %q: %v", prefix, err)
	}

	offsets := make([]flatbuffers.UOffsetT, 0, len(paths))
	for _, path := range paths {
		route, err := operatorfb.PutRIBRoute(builder, &path.Route, path.IsBest)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to convert route: %v", err)
		}
		operatorfb.MPLSRouteStart(builder)
		operatorfb.MPLSRouteAddRoute(builder, route)
		operatorfb.MPLSRouteAddWeight(builder, path.Route.Weight(m.weightCommunity))
		offsets = append(offsets, operatorfb.MPLSRouteEnd(builder))
	}

	entries := builder.CreateVectorOfTables(offsets)
	operatorfb.LookupMPLSRouteResponseStart(builder)
	operatorfb.LookupMPLSRouteResponseAddPrefix(builder, matched)
	operatorfb.LookupMPLSRouteResponseAddRoutes(builder, entries)
	builder.Finish(operatorfb.LookupMPLSRouteResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[operatorfb.LookupMPLSRouteResponse](builder), nil
}

type feedStream = grpc.ClientStreamingServer[operatorfb.FeedRIBRequest, xgrpc.FlatBuffer[operatorfb.UpdateSummary]]

type feedMessage struct {
	Update *operatorfb.FeedRIBRequest
	Err    error
}

// readFeed can receive the next batch while a flush or batch is queued.
//
// Cancellation releases a blocked send. gRPC ends a blocked receive when
// the handler returns.
func readFeed(ctx context.Context, stream feedStream) <-chan feedMessage {
	messages := make(chan feedMessage, 1)
	go func() {
		defer close(messages)
		for ctx.Err() == nil {
			update, err := stream.Recv()
			select {
			case messages <- feedMessage{Update: update, Err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return messages
}

// FeedRIB applies messages in order while reading up to two messages ahead.
//
// A route with a route distinguisher goes to the MPLS RIB of the same name
// and does not count towards the RIB readiness. A flush reports only the
// kinds of routes that arrived since the previous one.
func (m *RouteService) FeedRIB(stream feedStream) error {
	var (
		name          string
		err           error
		ribRef        *rib.RIB
		sessionID     uint64
		mplsRef       *rib.MPLSRIB
		mplsSessionID uint64
		l3Pending     bool
		mplsPending   bool
	)
	// The routes of one message, split by RIB. Their storage is reused for
	// the next message; the RIBs copy the routes they store.
	var l3Routes, mplsRoutes []rib.Route
	// Each batch takes each RIB lock once and preserves the order of
	// changes within that RIB.
	applyRoutes := func(batch *operatorfb.FeedRIBRequest) bool {
		clear(l3Routes)
		clear(mplsRoutes)
		l3Routes, mplsRoutes = l3Routes[:0], mplsRoutes[:0]
		var change operatorfb.Update
		for idx := range batch.UpdatesLength() {
			batch.Updates(&change, idx)
			route, err := change.ToRIBRoute()
			if err != nil {
				// An unconvertible route never reaches Update's fence, so a
				// superseded stream is closed here and its cleanup scheduled.
				if !ribRef.IsActive(sessionID) {
					return false
				}
				m.log.Error("failed to decode route update",
					zap.Uint64("session_id", sessionID),
					zap.Error(err),
				)
				continue
			}
			if route.RD != 0 {
				mplsRoutes = append(mplsRoutes, m.mplsRoute(route))
			} else {
				l3Routes = append(l3Routes, route)
			}
		}
		if len(mplsRoutes) > 0 {
			if !mplsRef.Update(mplsSessionID, mplsRoutes...) {
				return false
			}
			mplsPending = true
		}
		if len(l3Routes) > 0 {
			if !ribRef.Update(sessionID, l3Routes...) {
				return false
			}
			l3Pending = true
			m.onRIBUpdate(len(l3Routes))
		}
		return true
	}

	// gRPC can cancel the stream before returning a receive error.
	// Only handler exit should interrupt delivery of that error.
	ctx, cancel := context.WithCancel(context.WithoutCancel(stream.Context()))
	defer cancel()
	for message := range readFeed(ctx, stream) {
		update := message.Update
		err = message.Err
		if err == io.EOF {
			err = stream.SendAndClose(feedSummary)
			break
		}
		if err != nil {
			break
		}
		// The first message of a stream, a heartbeat included, starts its
		// session, so an import whose BIRD table is empty still takes the
		// RIB over.
		if ribRef == nil {
			name = string(update.Name())
			ribRef = m.getOrCreateRib(name)
			mplsRef = m.mplsRIBs.GetOrCreate(name)
			sessionID, mplsSessionID = m.newSessions(ribRef, mplsRef)
			m.log.Info("started FeedRIB session",
				zap.Uint64("session_id", sessionID),
				zap.String("name", name),
			)
			m.onRIBSessionStart(name, sessionID)
			// The older sessions' routes this one does not send again go
			// after the TTL, even when an older stream never ends.
			if sessionID > 1 {
				go ribRef.CleanupTask(sessionID-1, m.quitCh, m.ribTTL)
			}
			if mplsSessionID > 1 {
				go mplsRef.CleanupTask(mplsSessionID-1, m.quitCh, m.ribTTL)
			}
		}

		if !update.Heartbeat() && update.UpdatesLength() > 0 {
			if !applyRoutes(update) {
				err = m.terminateFeedRIBSession(stream, name, sessionID)
				break
			}
			continue
		}

		// Heartbeats and flushes bypass the session check on writes.
		if !ribRef.IsActive(sessionID) {
			err = m.terminateFeedRIBSession(stream, name, sessionID)
			break
		}
		if update.Heartbeat() {
			continue
		}
		m.log.Info("flushed routes due to FeedRIB flush event",
			zap.Uint64("session_id", sessionID),
			zap.String("name", name),
			zap.Bool("l3_changed", l3Pending),
			zap.Bool("mpls_changed", mplsPending),
		)
		if l3Pending {
			m.onChanged()
		}
		if mplsPending {
			m.onMPLSChanged()
		}
		l3Pending, mplsPending = false, false
	}

	if ribRef != nil {
		m.log.Info("ended FeedRIB session",
			zap.Uint64("session_id", sessionID),
			zap.String("name", name),
			zap.Duration("ttl", m.ribTTL),
		)
		m.onRIBSessionEnd(name, sessionID)
		go ribRef.CleanupTask(sessionID, m.quitCh, m.ribTTL)
		go mplsRef.CleanupTask(mplsSessionID, m.quitCh, m.ribTTL)
		m.onChanged()
		m.onMPLSChanged()
	}

	return err
}

// newSessions starts a stream's L3 and MPLS sessions as one step, so
// concurrent streams of one name never split the two RIBs between them.
func (m *RouteService) newSessions(ribRef *rib.RIB, mplsRef *rib.MPLSRIB) (uint64, uint64) {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()

	return ribRef.NewSession(), mplsRef.NewSession()
}

// mplsRoute turns a route whose label the dataplane cannot carry into a
// withdraw, so it neither displaces a valid route nor fails the push.
func (m *RouteService) mplsRoute(route rib.Route) rib.Route {
	if !route.ToRemove && route.Label() > routemplsfb.MaxMPLSLabel {
		m.log.Warn("mpls label out of range, treating the route as withdrawn",
			zap.Stringer("prefix", route.Prefix),
			zap.Uint32("label", route.Label()),
		)
		route.ToRemove = true
	}
	return route
}

// terminateFeedRIBSession warns that a stream lost its session to a newer
// one and closes the stream with an empty summary.
//
// It covers a route write rejected by the RIB's own fence and every
// non-writing message caught by the advisory liveness check, so any of
// them ends a superseded stream the same way.
func (m *RouteService) terminateFeedRIBSession(
	stream feedStream,
	name string,
	sessionID uint64,
) error {
	m.log.Warn("terminating FeedRIB session superseded by a newer one",
		zap.Uint64("session_id", sessionID),
		zap.String("name", name),
	)
	return stream.SendAndClose(feedSummary)
}

func (m *RouteService) getRib(name string) (*rib.RIB, bool) {
	return m.ribs.Get(name)
}

func (m *RouteService) getOrCreateRib(name string) *rib.RIB {
	return m.ribs.GetOrCreate(name)
}
