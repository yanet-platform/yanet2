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

// InsertMPLSRoute records a manual rule in the named MPLS RIB.
//
// Only a config the operator manages takes manual rules, and its RIB is
// created when missing. Any other name is NotFound even when a feed session
// has created its RIB, so a mistyped name cannot publish a new config.
func (m *RouteService) InsertMPLSRoute(
	ctx context.Context,
	req *operatorpb.InsertMPLSRouteRequest,
) (*operatorpb.InsertMPLSRouteResponse, error) {
	route, err := manualMPLSRule(req.GetPrefix(), req.GetDestination(), req.GetLabel())
	if err != nil {
		return nil, err
	}
	source, err := req.GetSource().ToAddr()
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid source (bytes=%x): %v", req.GetSource().GetAddr(), err)
	}
	if source.Unmap().Is4() != route.NextHop.Unmap().Is4() {
		return nil, status.Errorf(codes.InvalidArgument,
			"source %s and destination %s must be of one address family", source, route.NextHop)
	}
	route.Tunnel = &rib.MPLSTunnel{
		Source:  source.Unmap(),
		Weight:  req.GetWeight(),
		Counter: req.GetCounter(),
	}

	name := req.GetName()
	if !m.isConfigured(name) {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	m.mplsRIBs.GetOrCreate(name).UpdateRule(route)

	// Without a flush the MPLS loop publishes the change on its next poll.
	if req.GetDoFlush() {
		m.onMPLSChanged()
	}

	return &operatorpb.InsertMPLSRouteResponse{}, nil
}

// DeleteMPLSRoute withdraws a manual rule from the named MPLS RIB.
//
// A name the operator does not manage and a rule the RIB does not hold are
// both NotFound, each with its own message.
func (m *RouteService) DeleteMPLSRoute(
	ctx context.Context,
	req *operatorpb.DeleteMPLSRouteRequest,
) (*operatorpb.DeleteMPLSRouteResponse, error) {
	route, err := manualMPLSRule(req.GetPrefix(), req.GetDestination(), req.GetLabel())
	if err != nil {
		return nil, err
	}
	route.ToRemove = true

	name := req.GetName()
	if !m.isConfigured(name) {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}
	holder, ok := m.mplsRIBs.Get(name)
	if !ok || !holder.UpdateRule(route) {
		return nil, status.Errorf(codes.NotFound,
			"rule %s via %s label %d not found in config %q",
			route.Prefix, route.NextHop, route.Label(), name,
		)
	}

	// Without a flush the MPLS loop publishes the change on its next poll.
	if req.GetDoFlush() {
		m.onMPLSChanged()
	}

	return &operatorpb.DeleteMPLSRouteResponse{}, nil
}

// manualMPLSRule decodes the tunnel of a manual MPLS rule.
func manualMPLSRule(
	wirePrefix *commonpb.IPPrefix,
	wireDestination *commonpb.IPAddress,
	label uint32,
) (rib.Route, error) {
	prefix, err := wirePrefix.ToPrefix()
	if err != nil {
		return rib.Route{}, status.Errorf(codes.InvalidArgument, "invalid prefix: %v", err)
	}
	destination, err := wireDestination.ToAddr()
	if err != nil {
		return rib.Route{}, status.Errorf(codes.InvalidArgument, "invalid destination (bytes=%x): %v", wireDestination.GetAddr(), err)
	}

	return rib.Route{
		Prefix:         prefix,
		NextHop:        destination,
		SourceID:       rib.RouteSourceStatic,
		MplsLabelStack: []uint32{label},
		UpdatedAt:      time.Now(),
	}, nil
}

// FeedRIB receives a stream of route updates and applies them to the
// matching RIB. Session semantics mirror the legacy route-module
// implementation: a new stream supersedes any prior session for the
// same RIB and stale routes are cleaned up after RIBTTL.
//
// A route with a route distinguisher goes to the MPLS RIB of the same name
// and does not count towards the RIB readiness. A flush reports only the
// kinds of routes that arrived since the previous one.
func (m *RouteService) FeedRIB(stream operatorpb.RouteService_FeedRIBServer) error {
	var (
		update        *operatorpb.Update
		name          string
		err           error
		ribRef        *rib.RIB
		sessionID     uint64
		mplsRef       *rib.MPLSRIB
		mplsSessionID uint64
		// Whether a route of each kind landed since the previous flush.
		l3Pending   bool
		mplsPending bool
	)
	for {
		update, err = stream.Recv()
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

		// A heartbeat only proves the stream alive to its sender and changes
		// no routes, but a superseded stream ends on it like on a flush.
		if update.GetHeartbeat() {
			if !ribRef.IsActive(sessionID) {
				err = m.terminateFeedRIBSession(stream, name, sessionID)
				break
			}
			continue
		}

		if update.GetRoute() == nil {
			// A flush never reaches Update's fence, so a superseded stream is
			// closed here and its cleanup scheduled.
			if !ribRef.IsActive(sessionID) {
				err = m.terminateFeedRIBSession(stream, name, sessionID)
				break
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
			continue
		}

		route, convertErr := operatorpb.ToRIBRoute(update.GetRoute(), update.GetIsDelete())
		if convertErr != nil {
			// An unconvertible route never reaches Update's fence, so a
			// superseded stream is closed here and its cleanup scheduled.
			if !ribRef.IsActive(sessionID) {
				err = m.terminateFeedRIBSession(stream, name, sessionID)
				break
			}
			m.log.Error("failed to convert proto route to RIB route",
				zap.Uint64("session_id", sessionID),
				zap.Error(convertErr),
			)
			continue
		}
		if route.RD != 0 {
			if !mplsRef.Update(mplsSessionID, m.mplsRoute(*route)) {
				err = m.terminateFeedRIBSession(stream, name, sessionID)
				break
			}
			mplsPending = true
			continue
		}
		if !ribRef.Update(sessionID, *route) {
			err = m.terminateFeedRIBSession(stream, name, sessionID)
			break
		}
		l3Pending = true
		m.onRIBUpdate(1)
	}

	if ribRef != nil {
		m.log.Info("FeedRIB session ended; scheduling cleanup",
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
	stream operatorpb.RouteService_FeedRIBServer,
	name string,
	sessionID uint64,
) error {
	m.log.Warn("terminating FeedRIB session superseded by a newer one",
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
