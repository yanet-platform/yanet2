package rib

import (
	"cmp"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/common/go/maptrie"
)

// mplsRouteKey identifies an MPLS route within a prefix by its nexthop
// (tunnel destination) and route distinguisher.
type mplsRouteKey struct {
	destination netip.Addr
	rd          uint64
}

// mplsPeerRouteList holds, for one prefix, every peer's announcement of each
// (nexthop, RD), best first, so the best among peers can be selected.
type mplsPeerRouteList struct {
	routes map[mplsRouteKey][]Route
}

// MPLSRIB is the operator's MPLS routing table.
//
// It keeps every peer's announcement of a (nexthop, RD), sorted best first,
// without any neighbour resolution: an MPLS nexthop is a tunnel endpoint
// resolved downstream, not a directly attached neighbour. The best route of
// each (nexthop, RD) and the prefix's ECMP set among them are selected when
// the table is read, not stored, so each announcement is held once.
//
// Its feed sessions follow the plain RIB: a new stream supersedes the
// previous one, only the active session writes, and a cleanup pass removes
// the routes of ended sessions after a TTL.
type MPLSRIB struct {
	mu         sync.RWMutex
	peerRoutes maptrie.MapTrie[netip.Prefix, netip.Addr, mplsPeerRouteList]
	// changedAt is the time of the last change to the best routes, in Unix
	// nanoseconds, or zero before the first one.
	changedAt atomic.Int64
	// sessionID is the id of the active feed stream: the greatest id
	// NewSession has handed out, or zero before the first stream.
	sessionID atomic.Uint64
	log       *zap.Logger
}

// NewMPLSRIB returns an empty MPLSRIB.
func NewMPLSRIB(options ...Option) *MPLSRIB {
	opts := newRIBOptions()
	for _, o := range options {
		o(opts)
	}

	return &MPLSRIB{
		peerRoutes: maptrie.NewMapTrie[netip.Prefix, netip.Addr, mplsPeerRouteList](0),
		log:        opts.Log,
	}
}

// sameBest reports whether two best routes of one (nexthop, RD) publish the
// same tunnel and rank the same against the other routes of the prefix.
//
// The announcing peer and the bookkeeping fields do not reach route-mpls, so
// a change confined to them leaves the published table as it was.
func sameBest(first Route, second Route) bool {
	return first.NextHop == second.NextHop &&
		first.RD == second.RD &&
		slices.Equal(first.MplsLabelStack, second.MplsLabelStack) &&
		first.Weight() == second.Weight() &&
		routeCompare(first, second) == 0
}

// Withdraw drops the peer's announcement and reports whether the best route
// of its (nexthop, RD) changed.
func (m mplsPeerRouteList) Withdraw(route Route) (mplsPeerRouteList, bool) {
	key := mplsRouteKey{
		destination: route.NextHop,
		rd:          route.RD,
	}

	items := m.routes[key]
	// BGP may send a withdraw without any preceding update.
	idx := slices.IndexFunc(items, func(known Route) bool { return known.Peer == route.Peer })
	if idx == -1 {
		return m, false
	}

	previous := items[0]
	items = slices.Delete(items, idx, idx+1)
	if len(items) == 0 {
		delete(m.routes, key)
		return m, true
	}

	m.routes[key] = items
	return m, idx == 0 && !sameBest(previous, items[0])
}

// Stale returns every peer's announcement stored by a session up to and
// including sessionID.
func (m mplsPeerRouteList) Stale(sessionID uint64) []Route {
	var stale []Route
	for _, routes := range m.routes {
		for _, route := range routes {
			if route.SessionID <= sessionID {
				stale = append(stale, route)
			}
		}
	}
	return stale
}

// Update records the peer's announcement and reports whether the best route
// of its (nexthop, RD) changed.
func (m mplsPeerRouteList) Update(route Route) (mplsPeerRouteList, bool) {
	key := mplsRouteKey{
		destination: route.NextHop,
		rd:          route.RD,
	}

	items, ok := m.routes[key]
	if !ok {
		m.routes[key] = []Route{route}
		return m, true
	}
	previous := items[0]

	idx := slices.IndexFunc(
		items,
		func(known Route) bool {
			return known.Peer == route.Peer
		},
	)
	if idx == -1 {
		items = append(items, route)
	} else {
		items[idx] = route
	}

	// A stable sort keeps equally preferred routes in order, so their best
	// stays put while another of them changes.
	slices.SortStableFunc(items, routeCompareRev)

	m.routes[key] = items
	return m, !sameBest(previous, items[0])
}

// AppendBest appends the prefix's ECMP set, one route per tunnel, ordered by
// tunnel destination, label and RD.
//
// The set is the best route of each (nexthop, RD) among those that tie for
// best. route-mpls tells tunnels apart by destination and label only, so of
// the routes of several RDs that reach one tunnel only the route with the
// lowest RD is kept, carrying its weight. tied is scratch space the caller
// passes from prefix to prefix, returned grown for reuse.
func (m mplsPeerRouteList) AppendBest(routes []Route, tied []*Route) ([]Route, []*Route) {
	var best *Route
	for _, items := range m.routes {
		if best == nil || routeCompare(items[0], *best) > 0 {
			best = &items[0]
		}
	}
	if best == nil {
		return routes, tied
	}

	tied = tied[:0]
	for _, items := range m.routes {
		if routeCompare(items[0], *best) == 0 {
			tied = append(tied, &items[0])
		}
	}
	slices.SortFunc(tied, compareTunnelRoutes)

	for idx, route := range tied {
		if idx > 0 && sameTunnel(tied[idx-1], route) {
			continue
		}
		// The copy shares its slices with the RIB. That is safe because the
		// RIB replaces a stored route whole and never writes into them.
		routes = append(routes, *route)
	}
	return routes, tied
}

// sameTunnel reports whether two routes reach the same route-mpls tunnel:
// the same destination, an IPv4-mapped address matching its IPv4 one, under
// the same outermost label.
func sameTunnel(first *Route, second *Route) bool {
	return first.NextHop.Unmap() == second.NextHop.Unmap() &&
		first.Label() == second.Label()
}

// compareTunnelRoutes orders routes by tunnel destination, label and RD.
func compareTunnelRoutes(first *Route, second *Route) int {
	return cmp.Or(
		first.NextHop.Unmap().Compare(second.NextHop.Unmap()),
		cmp.Compare(first.Label(), second.Label()),
		cmp.Compare(first.RD, second.RD),
	)
}

// Best returns the best routes of every prefix, one per tunnel: the table a
// whole-table resend publishes.
func (m *MPLSRIB) Best() []Route {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var routes []Route
	var tied []*Route
	for idx := range m.peerRoutes {
		for _, list := range m.peerRoutes[idx] {
			routes, tied = list.AppendBest(routes, tied)
		}
	}
	return routes
}

// ChangedAt returns when the best routes last changed, or the zero time
// before the first change.
func (m *MPLSRIB) ChangedAt() time.Time {
	nanos := m.changedAt.Load()
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos)
}

// NewSession starts a feed stream and returns its id, superseding the
// previous stream.
//
// As in the plain RIB, allocating the id and making it the active one is a
// single atomic increment.
func (m *MPLSRIB) NewSession() uint64 {
	return m.sessionID.Add(1)
}

// IsActive reports whether sessionID currently names the active feed stream,
// never true for id zero.
//
// It is advisory only: whether a write lands is decided by the fence in
// Update, under the write lock.
func (m *MPLSRIB) IsActive(sessionID uint64) bool {
	return sessionID != 0 && m.sessionID.Load() == sessionID
}

// Update stamps the routes with sessionID and applies them, reporting
// whether the session is still the active one.
//
// Only the active session's id is accepted, never zero, and a rejected write
// leaves the RIB unmutated. The check and the mutation share one locked
// section, as in the plain RIB. The change time moves when the best route of
// a (nexthop, RD) changes.
func (m *MPLSRIB) Update(sessionID uint64, routes ...Route) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.IsActive(sessionID) {
		return false
	}

	changed := false
	for _, route := range routes {
		route.SessionID = sessionID
		if m.apply(route) {
			changed = true
		}
	}
	if changed {
		m.touch()
	}
	return true
}

// touch records a change to the best routes.
func (m *MPLSRIB) touch() {
	m.changedAt.Store(time.Now().UnixNano())
}

// CleanupTask removes, after the TTL, the routes of every session up to and
// including sessionID.
//
// It is launched when a feed stream ends, targeting that stream's routes, and
// when a stream starts, targeting the routes of the older ones it does not
// send again. Each removal is a withdraw, so a surviving peer's announcement
// takes over where one exists. The quit channel stops the task early.
func (m *MPLSRIB) CleanupTask(sessionID uint64, quit chan bool, ttl time.Duration) {
	select {
	case <-quit:
		m.log.Info("mpls rib cleanup task cancelled before timeout",
			zap.Uint64("session_id", sessionID),
		)
		return
	case <-time.After(ttl):
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Collect first, so the pass never walks the structure it rewrites.
	var stale []Route
	for idx := range m.peerRoutes {
		for _, list := range m.peerRoutes[idx] {
			stale = append(stale, list.Stale(sessionID)...)
		}
	}

	changed := false
	for _, route := range stale {
		select {
		case <-quit:
			m.log.Info("mpls rib cleanup task interrupted during cleanup",
				zap.Uint64("session_id", sessionID),
			)
			if changed {
				m.touch()
			}
			return
		default:
		}

		route.ToRemove = true
		if m.apply(route) {
			changed = true
		}
	}
	if changed {
		m.touch()
	}

	m.log.Info("mpls rib cleanup task completed",
		zap.Uint64("session_id", sessionID),
		zap.Int("removed_count", len(stale)),
	)
}

// apply records or withdraws one announcement and reports whether the best
// route of its (nexthop, RD) changed. The caller must hold the write lock.
func (m *MPLSRIB) apply(route Route) bool {
	changed := false

	if route.ToRemove {
		m.peerRoutes.UpdateOrDelete(
			route.Prefix,
			func(m mplsPeerRouteList) (mplsPeerRouteList, bool) {
				m, changed = m.Withdraw(route)
				return m, len(m.routes) == 0
			},
		)
		return changed
	}

	m.peerRoutes.InsertOrUpdate(
		route.Prefix,
		func() mplsPeerRouteList {
			changed = true
			return mplsPeerRouteList{
				routes: map[mplsRouteKey][]Route{
					{destination: route.NextHop, rd: route.RD}: {route},
				},
			}
		},
		func(m mplsPeerRouteList) mplsPeerRouteList {
			m, changed = m.Update(route)
			return m
		},
	)
	return changed
}
