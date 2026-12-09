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

// mplsPathKey identifies a BGP path within a prefix.
//
// A peer re-announcing a path keeps its GlobalID, so a new nexthop or label
// replaces the path instead of adding one. The RD is part of the VPN
// network a path belongs to.
type mplsPathKey struct {
	rd       uint64
	peer     netip.Addr
	globalID uint32
}

func newMPLSPathKey(route Route) mplsPathKey {
	return mplsPathKey{
		rd:       route.RD,
		peer:     route.Peer,
		globalID: route.GlobalID,
	}
}

// mplsPathList holds the paths of one prefix.
type mplsPathList struct {
	paths map[mplsPathKey]Route
}

// MPLSRIB is the operator's MPLS routing table.
//
// An MPLS nexthop is a tunnel endpoint, so it needs no neighbour
// resolution. The ECMP set of a prefix is selected when the table is read,
// not stored. Feed sessions work as in the plain RIB.
type MPLSRIB struct {
	mu       sync.RWMutex
	prefixes maptrie.MapTrie[netip.Prefix, netip.Addr, mplsPathList]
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
		prefixes: maptrie.NewMapTrie[netip.Prefix, netip.Addr, mplsPathList](0),
		log:      opts.Log,
	}
}

// Withdraw drops the path and reports whether the published tunnels of the
// prefix changed.
func (m mplsPathList) Withdraw(route Route) (mplsPathList, bool) {
	key := newMPLSPathKey(route)
	// BGP may send a withdraw without any preceding update.
	if _, ok := m.paths[key]; !ok {
		return m, false
	}

	before := m.AppendBest(nil)
	delete(m.paths, key)
	return m, !samePublished(before, m.AppendBest(nil))
}

// Stale returns the paths stored by sessionID and older sessions.
func (m mplsPathList) Stale(sessionID uint64) []Route {
	var stale []Route
	for _, route := range m.paths {
		if route.SessionID <= sessionID {
			stale = append(stale, route)
		}
	}
	return stale
}

// Update records the path, replacing an earlier version of it, and reports
// whether the published tunnels of the prefix changed.
func (m mplsPathList) Update(route Route) (mplsPathList, bool) {
	before := m.AppendBest(nil)
	m.paths[newMPLSPathKey(route)] = route
	return m, !samePublished(before, m.AppendBest(nil))
}

// AppendBest appends the prefix's ECMP set to routes, one route per
// tunnel, ordered by destination and label.
//
// The set holds every path that ties for the best of the prefix. route-mpls
// tells tunnels apart by destination and label only, so of several paths
// reaching one tunnel the one with the lowest RD, then peer and GlobalID is
// kept.
//
// The appended routes share their slices with the RIB, which replaces a
// stored route whole and never writes into them.
func (m mplsPathList) AppendBest(routes []Route) []Route {
	var best *Route
	tied := make([]*Route, 0, len(m.paths))
	for key := range m.paths {
		route := m.paths[key]
		switch {
		case best == nil || routeCompare(route, *best) > 0:
			best = &route
			tied = append(tied[:0], &route)
		case routeCompare(route, *best) == 0:
			tied = append(tied, &route)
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

// samePublished reports whether two ECMP sets of a prefix publish the same
// route-mpls rules. Any large community change counts, weight included.
func samePublished(first []Route, second []Route) bool {
	return slices.EqualFunc(first, second, func(first Route, second Route) bool {
		return sameTunnel(&first, &second) &&
			slices.Equal(first.LargeCommunities, second.LargeCommunities)
	})
}

// sameTunnel reports whether two routes reach the same route-mpls tunnel.
// An IPv4-mapped destination matches its IPv4 one.
func sameTunnel(first *Route, second *Route) bool {
	return first.NextHop.Unmap() == second.NextHop.Unmap() &&
		first.Label() == second.Label()
}

// compareTunnelRoutes orders routes by destination and label, then by the
// RD, peer and GlobalID that pick one path of a tunnel.
func compareTunnelRoutes(first *Route, second *Route) int {
	return cmp.Or(
		first.NextHop.Unmap().Compare(second.NextHop.Unmap()),
		cmp.Compare(first.Label(), second.Label()),
		cmp.Compare(first.RD, second.RD),
		first.Peer.Compare(second.Peer),
		cmp.Compare(first.GlobalID, second.GlobalID),
	)
}

// Best returns the ECMP set of every prefix: the whole route-mpls table.
func (m *MPLSRIB) Best() []Route {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var routes []Route
	for idx := range m.prefixes {
		for _, list := range m.prefixes[idx] {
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
	for idx := range m.prefixes {
		for _, list := range m.prefixes[idx] {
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

// apply records or withdraws one path and reports whether the published
// tunnels of its prefix changed. The caller holds the write lock.
func (m *MPLSRIB) apply(route Route) bool {
	changed := false

	if route.ToRemove {
		m.prefixes.UpdateOrDelete(
			route.Prefix,
			func(m mplsPathList) (mplsPathList, bool) {
				m, changed = m.Withdraw(route)
				return m, len(m.paths) == 0
			},
		)
		return changed
	}

	m.prefixes.InsertOrUpdate(
		route.Prefix,
		func() mplsPathList {
			changed = true
			return mplsPathList{
				paths: map[mplsPathKey]Route{newMPLSPathKey(route): route},
			}
		},
		func(m mplsPathList) mplsPathList {
			m, changed = m.Update(route)
			return m
		},
	)
	return changed
}
