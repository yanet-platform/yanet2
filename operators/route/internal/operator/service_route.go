package operator

import (
	"context"
	"io"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	"github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
)

// RouteService implements the operator-owned RouteService surface.
//
// Mutation RPCs update the RIB held in this process, and a flush or the end
// of a feed session reports the change. The desired state is rebuilt from
// the RIB on such a report, and within a reconcile interval after an
// unreported change; the gateways get FIBs built from it.
type RouteService struct {
	operatorpb.UnimplementedRouteServiceServer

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
	req *operatorpb.ListConfigsRequest,
) (*operatorpb.ListConfigsResponse, error) {
	return &operatorpb.ListConfigsResponse{
		Configs: m.Configs(),
	}, nil
}

// Snapshot returns a snapshot of all RIBs keyed by config name.
func (m *RouteService) Snapshot() map[string]*rib.RIB {
	return m.ribs.Snapshot()
}

func (m *RouteService) ShowRoutes(
	ctx context.Context,
	req *operatorpb.ShowRoutesRequest,
) (*operatorpb.ShowRoutesResponse, error) {
	name := req.GetName()
	holder, ok := m.getRib(name)
	if !ok {
		if m.isConfigured(name) {
			return &operatorpb.ShowRoutesResponse{}, nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}
	ribDump := holder.DumpRoutes()

	response := &operatorpb.ShowRoutesResponse{}

	for prefixLen := range ribDump {
		for prefix, routesList := range ribDump[prefixLen] {
			if len(routesList.Routes) == 0 {
				continue
			}

			if req.GetIpv4Only() && !prefix.Addr().Is4() {
				continue
			}
			if req.GetIpv6Only() && !prefix.Addr().Is6() {
				continue
			}

			bestMask := routesList.BestPerSourceMask()
			for idx, r := range routesList.Routes {
				route, err := operatorpb.FromRIBRoute(&r, bestMask[idx])
				if err != nil {
					return nil, status.Errorf(codes.Internal, "failed to convert route: %v", err)
				}
				response.Routes = append(response.Routes, route)
			}
		}
	}

	return response, nil
}

func (m *RouteService) LookupRoute(
	ctx context.Context,
	req *operatorpb.LookupRouteRequest,
) (*operatorpb.LookupRouteResponse, error) {
	name := req.GetName()
	addr, err := req.GetIpAddr().ToAddr()
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid ip_addr (bytes=%x): %v", req.GetIpAddr().GetAddr(), err)
	}

	holder, ok := m.getRib(name)
	if !ok {
		if m.isConfigured(name) {
			return &operatorpb.LookupRouteResponse{}, nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	prefix, routes, ok := holder.LongestMatch(addr)
	if !ok {
		return &operatorpb.LookupRouteResponse{}, nil
	}

	matched, err := commonpb.NewIPPrefixFromPrefix(prefix)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to convert matched prefix %q: %v", prefix, err)
	}

	response := &operatorpb.LookupRouteResponse{
		Prefix: matched,
		Routes: make([]*operatorpb.Route, 0, len(routes.Routes)),
	}

	bestMask := routes.BestPerSourceMask()
	for idx, r := range routes.Routes {
		route, err := operatorpb.FromRIBRoute(&r, bestMask[idx])
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to convert route: %v", err)
		}
		response.Routes = append(response.Routes, route)
	}

	return response, nil
}

func (m *RouteService) InsertRoute(
	ctx context.Context,
	req *operatorpb.InsertRouteRequest,
) (*operatorpb.InsertRouteResponse, error) {
	name := req.GetName()
	prefix, err := req.GetPrefix().ToPrefix()
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid prefix: %v", err)
	}

	addrs := req.GetNexthopAddrs()
	nexthops := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		nexthop, parseErr := a.ToAddr()
		if parseErr != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid nexthop_addrs entry (bytes=%x): %v", a.GetAddr(), parseErr)
		}
		nexthops = append(nexthops, nexthop)
	}

	sourceID := req.RouteSourceID()
	holder := m.getOrCreateRib(name)

	for _, nexthopAddr := range nexthops {
		if err := holder.AddUnicastRoute(prefix, nexthopAddr, sourceID); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to add unicast route: %v", err)
		}
	}

	// Wake the reconcile loop only when the caller explicitly asks for a
	// flush — otherwise the RIB mutation is buffered until a later flush.
	if req.GetDoFlush() {
		m.onChanged()
	}

	return &operatorpb.InsertRouteResponse{}, nil
}

func (m *RouteService) DeleteRoute(
	ctx context.Context,
	req *operatorpb.DeleteRouteRequest,
) (*operatorpb.DeleteRouteResponse, error) {
	name := req.GetName()
	prefix, err := req.GetPrefix().ToPrefix()
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid prefix: %v", err)
	}

	addrs := req.GetNexthopAddrs()
	nexthops := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		nexthop, parseErr := a.ToAddr()
		if parseErr != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid nexthop_addrs entry (bytes=%x): %v", a.GetAddr(), parseErr)
		}
		nexthops = append(nexthops, nexthop)
	}

	sourceID := req.RouteSourceID()
	holder, ok := m.getRib(name)
	if !ok {
		if m.isConfigured(name) {
			return &operatorpb.DeleteRouteResponse{}, nil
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
	if req.GetDoFlush() {
		m.onChanged()
	}

	return &operatorpb.DeleteRouteResponse{}, nil
}

func (m *RouteService) FlushRoutes(
	ctx context.Context,
	req *operatorpb.FlushRoutesRequest,
) (*operatorpb.FlushRoutesResponse, error) {
	name := req.GetName()
	if _, ok := m.getRib(name); !ok {
		if m.isConfigured(name) {
			return &operatorpb.FlushRoutesResponse{}, nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	m.onChanged()

	return &operatorpb.FlushRoutesResponse{}, nil
}

// CountMPLSRoutes counts the prefixes and paths of the named MPLS RIB.
func (m *RouteService) CountMPLSRoutes(
	ctx context.Context,
	req *operatorpb.CountMPLSRoutesRequest,
) (*operatorpb.CountMPLSRoutesResponse, error) {
	name := req.GetName()
	holder, ok := m.mplsRIBs.Get(name)
	if !ok {
		if m.isConfigured(name) {
			return &operatorpb.CountMPLSRoutesResponse{}, nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	count := holder.Count(!req.GetIpv6Only(), !req.GetIpv4Only())

	response := &operatorpb.CountMPLSRoutesResponse{
		Prefixes:  uint64(count.Prefixes),
		Published: uint64(count.Published),
	}
	for _, source := range slices.Sorted(maps.Keys(count.Routes)) {
		response.Sources = append(response.Sources, &operatorpb.MPLSSourceCount{
			Source: operatorpb.RouteSourceID(source),
			Routes: uint64(count.Routes[source]),
		})
	}

	return response, nil
}

// LookupMPLSRoute returns the paths of the longest prefix of the named MPLS
// RIB that covers the address.
func (m *RouteService) LookupMPLSRoute(
	ctx context.Context,
	req *operatorpb.LookupMPLSRouteRequest,
) (*operatorpb.LookupMPLSRouteResponse, error) {
	name := req.GetName()
	addr, err := req.GetIpAddr().ToAddr()
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid ip_addr (bytes=%x): %v", req.GetIpAddr().GetAddr(), err)
	}

	holder, ok := m.mplsRIBs.Get(name)
	if !ok {
		if m.isConfigured(name) {
			return &operatorpb.LookupMPLSRouteResponse{}, nil
		}
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	prefix, paths, ok := holder.LongestMatch(addr)
	if !ok {
		return &operatorpb.LookupMPLSRouteResponse{}, nil
	}

	matched, err := commonpb.NewIPPrefixFromPrefix(prefix)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to convert matched prefix %q: %v", prefix, err)
	}

	response := &operatorpb.LookupMPLSRouteResponse{
		Prefix: matched,
		Routes: make([]*operatorpb.MPLSRoute, 0, len(paths)),
	}
	for _, path := range paths {
		route, err := operatorpb.FromRIBRoute(&path.Route, path.IsBest)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to convert route: %v", err)
		}
		response.Routes = append(response.Routes, &operatorpb.MPLSRoute{
			Route:  route,
			Weight: path.Route.Weight(m.weightCommunity),
		})
	}

	return response, nil
}

type feedMessage struct {
	Update *operatorpb.FeedRIBBatchRequest
	Err    error
}

// feedReader starts reading ahead when the first batch arrives.
type feedReader struct {
	stream  operatorpb.RouteService_FeedRIBBatchServer
	pending chan feedMessage
	taken   chan struct{}
	stop    chan struct{}
}

func (m *feedReader) read() feedMessage {
	update, err := m.stream.Recv()
	return feedMessage{Update: update, Err: err}
}

func (m *feedReader) Next() feedMessage {
	if m.pending == nil {
		message := m.read()
		if message.Err == nil && !message.Update.GetHeartbeat() && len(message.Update.GetUpdates()) > 0 {
			m.pending = make(chan feedMessage, 1)
			m.taken = make(chan struct{})
			m.stop = make(chan struct{})
			go m.readAhead()
		}
		return message
	}

	message := <-m.pending
	if message.Err == nil && len(message.Update.GetUpdates()) > 0 {
		m.taken <- struct{}{}
	}
	return message
}

// readAhead lets a flush wait in the queue while decoding the next batch.
// A data message must reach the writer before another read can start.
func (m *feedReader) readAhead() {
	for {
		select {
		case <-m.stop:
			return
		default:
		}
		message := m.read()
		select {
		case m.pending <- message:
		case <-m.stop:
			return
		}
		if message.Err != nil {
			return
		}
		if len(message.Update.GetUpdates()) > 0 {
			select {
			case <-m.taken:
			case <-m.stop:
				return
			}
		}
	}
}

// Close releases a queued reader on early session termination. gRPC
// cancels any in-flight receive when the handler returns.
func (m *feedReader) Close() {
	if m.stop != nil {
		close(m.stop)
	}
}

// FeedRIBBatch overlaps receiving the next batch with applying the current one.
//
// A route with a route distinguisher goes to the MPLS RIB of the same name
// and does not count towards the RIB readiness. A flush reports only the
// kinds of routes that arrived since the previous one.
func (m *RouteService) FeedRIBBatch(stream operatorpb.RouteService_FeedRIBBatchServer) error {
	reader := feedReader{stream: stream}
	defer reader.Close()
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
	// applyRoutes writes the routes of one message with one Update per RIB,
	// so a batch takes each RIB lock once. Each RIB still sees its routes in
	// the order they were sent.
	applyRoutes := func(changes []*operatorpb.FeedRIBBatchRequest_Update) bool {
		clear(l3Routes)
		clear(mplsRoutes)
		l3Routes, mplsRoutes = l3Routes[:0], mplsRoutes[:0]
		for _, change := range changes {
			route, err := operatorpb.ToRIBRoute(change.GetRoute(), change.GetIsDelete())
			if err != nil {
				// An unconvertible route never reaches Update's fence, so a
				// superseded stream is closed here and its cleanup scheduled.
				if !ribRef.IsActive(sessionID) {
					return false
				}
				m.log.Error("failed to convert proto route to RIB route",
					zap.Uint64("session_id", sessionID),
					zap.Error(err),
				)
				continue
			}
			if route.RD != 0 {
				mplsRoutes = append(mplsRoutes, m.mplsRoute(*route))
			} else {
				l3Routes = append(l3Routes, *route)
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

	for {
		message := reader.Next()
		update := message.Update
		err = message.Err
		if err == io.EOF {
			err = stream.SendAndClose(&operatorpb.UpdateSummary{})
			break
		}
		if err != nil {
			break
		}
		// The first message of a stream, a heartbeat included, starts its
		// session, so an import whose BIRD table is empty still takes the
		// RIB over.
		if ribRef == nil {
			name = update.GetName()
			ribRef = m.getOrCreateRib(name)
			mplsRef = m.mplsRIBs.GetOrCreate(name)
			sessionID, mplsSessionID = m.newSessions(ribRef, mplsRef)
			m.log.Info("started FeedRIBBatch session",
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

		if !update.GetHeartbeat() && len(update.GetUpdates()) > 0 {
			if !applyRoutes(update.GetUpdates()) {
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
		if update.GetHeartbeat() {
			continue
		}
		m.log.Info("flushed FeedRIBBatch routes",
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
		m.log.Info("ended RIB session and scheduled cleanup",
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
	if !route.ToRemove && route.Label() > routemplspb.MaxMPLSLabel {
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
	stream operatorpb.RouteService_FeedRIBBatchServer,
	name string,
	sessionID uint64,
) error {
	m.log.Warn("terminating FeedRIBBatch session superseded by a newer one",
		zap.Uint64("session_id", sessionID),
		zap.String("name", name),
	)
	return stream.SendAndClose(&operatorpb.UpdateSummary{})
}

func (m *RouteService) getRib(name string) (*rib.RIB, bool) {
	return m.ribs.Get(name)
}

func (m *RouteService) getOrCreateRib(name string) *rib.RIB {
	return m.ribs.GetOrCreate(name)
}
