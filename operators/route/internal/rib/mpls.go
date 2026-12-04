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

// mplsRouteKey identifies an MPLS route within a prefix.
type mplsRouteKey struct {
	destination netip.Addr
	rd          uint64
}

// mplsPeerRouteList holds the routes of one prefix: every peer's
// announcement of each (nexthop, RD), best first.
type mplsPeerRouteList struct {
	routes map[mplsRouteKey][]Route
}

// MPLSRIB is the operator's MPLS routing table.
//
// An MPLS nexthop is a tunnel endpoint, so it needs no neighbour
// resolution. The ECMP set of a prefix is selected when the table is read,
// not stored. Feed sessions work as in the plain RIB.
type MPLSRIB struct {
	mu         sync.RWMutex
	peerRoutes maptrie.MapTrie[netip.Prefix, netip.Addr, mplsPeerRouteList]
	// changedAt is the last change to the best routes in Unix nanoseconds,
	// zero before the first one.
	changedAt atomic.Int64
	// sessionID is the active feed stream, zero before the first one.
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
// same rule and rank the same.
//
// The peer and the bookkeeping fields do not reach route-mpls, so a change
// to them alone is no change.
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

// Stale returns the routes stored by sessionID and older sessions.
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

	idx := slices.IndexFunc(items, func(known Route) bool { return known.Peer == route.Peer })
	if idx == -1 {
		items = append(items, route)
	} else {
		items[idx] = route
	}

	// A stable sort keeps the best of equally preferred routes in place.
	slices.SortStableFunc(items, routeCompareRev)

	m.routes[key] = items
	return m, !sameBest(previous, items[0])
}

// AppendBest appends the prefix's ECMP set to routes, one route per
// tunnel, ordered by destination, label and RD.
//
// The set holds the best route of each (nexthop, RD) that ties for the best
// of the prefix. route-mpls tells tunnels apart by destination and label
// only, so of several RDs reaching one tunnel the lowest RD is kept.
//
// The appended routes share their slices with the RIB, which replaces a
// stored route whole and never writes into them.
func (m mplsPeerRouteList) AppendBest(routes []Route) []Route {
	var best *Route
	for _, items := range m.routes {
		if best == nil || routeCompare(items[0], *best) > 0 {
			best = &items[0]
		}
	}
	if best == nil {
		return routes
	}

	tied := make([]*Route, 0, len(m.routes))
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
		routes = append(routes, *route)
	}
	return routes
}

// sameTunnel reports whether two routes reach the same route-mpls tunnel.
// An IPv4-mapped destination matches its IPv4 one.
func sameTunnel(first *Route, second *Route) bool {
	return first.NextHop.Unmap() == second.NextHop.Unmap() &&
		first.Label() == second.Label()
}

// compareTunnelRoutes orders routes by destination, label and RD.
func compareTunnelRoutes(first *Route, second *Route) int {
	return cmp.Or(
		first.NextHop.Unmap().Compare(second.NextHop.Unmap()),
		cmp.Compare(first.Label(), second.Label()),
		cmp.Compare(first.RD, second.RD),
	)
}

// Best returns the ECMP set of every prefix: the whole route-mpls table.
func (m *MPLSRIB) Best() []Route {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var routes []Route
	for idx := range m.peerRoutes {
		for _, list := range m.peerRoutes[idx] {
			routes = list.AppendBest(routes)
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

// NewSession starts a feed stream that supersedes the previous one and
// returns its id.
func (m *MPLSRIB) NewSession() uint64 {
	return m.sessionID.Add(1)
}

// IsActive reports whether sessionID is the active feed stream.
//
// It is advisory: Update decides under the write lock whether a write lands.
func (m *MPLSRIB) IsActive(sessionID uint64) bool {
	return sessionID != 0 && m.sessionID.Load() == sessionID
}

// Update applies the routes of the session and reports whether it is still
// the active one. A write of an inactive session changes nothing.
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

// CleanupTask withdraws, after the TTL, the routes of sessionID and older
// sessions that no newer session sent again. The quit channel stops it
// early.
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

// apply records or withdraws one route and reports whether the best route
// of its (nexthop, RD) changed. The caller holds the write lock.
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
