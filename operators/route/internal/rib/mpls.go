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

// mplsPathList holds the paths of one prefix and its manual rules.
type mplsPathList struct {
	paths map[mplsPathKey]Route
	// rules are the tunnels set by hand, one per destination and label,
	// ordered by tunnel.
	rules []Route
}

// IsEmpty reports whether the prefix has neither paths nor rules.
func (m mplsPathList) IsEmpty() bool {
	return len(m.paths) == 0 && len(m.rules) == 0
}

// MPLSPath is a path of the MPLS RIB and whether it is published.
type MPLSPath struct {
	Route  Route
	IsBest bool
}

// MPLSRIB is the operator's MPLS routing table.
//
// An MPLS nexthop is a tunnel endpoint, so it needs no neighbour
// resolution. The ECMP set of a prefix is selected when the table is read,
// not stored. Feed sessions work as in the plain RIB.
//
// Manual rules are kept apart from the BGP paths and outlive feed sessions.
// They extend the BGP tunnels of their prefix, and a rule replaces the BGP
// tunnel with its destination and label.
type MPLSRIB struct {
	mu       sync.RWMutex
	prefixes maptrie.MapTrie[netip.Prefix, netip.Addr, mplsPathList]
	// changedAt is the last change to the best routes in Unix nanoseconds,
	// zero before the first one.
	changedAt atomic.Int64
	// sessionID is the active feed stream, zero before the first one.
	sessionID atomic.Uint64
	// sizeMu guards sizes, so a count reads them without the RIB lock.
	sizeMu sync.Mutex
	// sizes holds the size of the IPv4 prefixes, then of the IPv6 ones.
	sizes [2]mplsSize
	log   *zap.Logger
}

// mplsSize is the size of the prefixes of one address family.
//
// The RIB keeps it up to date on every change, so counting a table of
// millions of routes reads a few numbers instead of walking it.
type mplsSize struct {
	// prefixes is the number of prefixes with a path.
	prefixes int
	// published is the number of tunnels the prefixes publish.
	published int
	// routes is the number of paths of each source.
	routes map[RouteSourceID]int
}

func newMPLSSize() mplsSize {
	return mplsSize{routes: map[RouteSourceID]int{}}
}

// AddPublished adds the change from before to after to the published
// tunnels and reports whether the published tunnels changed.
func (m *mplsSize) AddPublished(before []Route, after []Route) bool {
	m.published += len(after) - len(before)
	return !samePublished(before, after)
}

// AddPrefix counts a prefix that the route creates with itself as its only
// path.
func (m *mplsSize) AddPrefix(route Route) {
	m.prefixes++
	m.published++
	m.routes[route.SourceID]++
}

// RemovePrefix uncounts a prefix whose last path is gone.
func (m *mplsSize) RemovePrefix() {
	m.prefixes--
}

// AddRoute counts a path of the source.
func (m *mplsSize) AddRoute(source RouteSourceID) {
	m.routes[source]++
}

// RemoveRoute uncounts a path of the source.
func (m *mplsSize) RemoveRoute(source RouteSourceID) {
	m.routes[source]--
}

// AddTo adds the size to count.
func (m *mplsSize) AddTo(count *MPLSCount) {
	count.Prefixes += m.prefixes
	count.Published += m.published
	for source, routes := range m.routes {
		if routes > 0 {
			count.Routes[source] += routes
		}
	}
}

// NewMPLSRIB returns an empty MPLSRIB.
func NewMPLSRIB(options ...Option) *MPLSRIB {
	opts := newRIBOptions()
	for _, o := range options {
		o(opts)
	}

	return &MPLSRIB{
		prefixes: maptrie.NewMapTrie[netip.Prefix, netip.Addr, mplsPathList](0),
		sizes:    [2]mplsSize{newMPLSSize(), newMPLSSize()},
		log:      opts.Log,
	}
}

// Withdraw drops the path, moves size by the change, and reports whether
// the published tunnels of the prefix changed.
func (m mplsPathList) Withdraw(route Route, size *mplsSize) (mplsPathList, bool) {
	key := newMPLSPathKey(route)
	// BGP may send a withdraw without any preceding update.
	stored, ok := m.paths[key]
	if !ok {
		return m, false
	}

	before := m.AppendBest(nil)
	delete(m.paths, key)
	size.RemoveRoute(stored.SourceID)
	return m, size.AddPublished(before, m.AppendBest(nil))
}

// UpdateRule records the rule, replacing the one with its destination and
// label, or withdraws that one when the rule is marked for removal. It
// moves size by the change and reports whether the published tunnels of
// the prefix changed.
func (m mplsPathList) UpdateRule(rule Route, size *mplsSize) (mplsPathList, bool) {
	before := m.AppendBest(nil)

	idx, found := m.findRule(&rule)
	switch {
	case rule.ToRemove && !found:
		return m, false
	case rule.ToRemove:
		m.rules = slices.Delete(slices.Clone(m.rules), idx, idx+1)
		size.RemoveRoute(rule.SourceID)
	case !found:
		m.rules = slices.Insert(slices.Clone(m.rules), idx, rule)
		size.AddRoute(rule.SourceID)
	default:
		m.rules = slices.Clone(m.rules)
		m.rules[idx] = rule
	}

	return m, size.AddPublished(before, m.AppendBest(nil))
}

// HasRule reports whether the prefix holds a rule with the destination and
// label of rule.
func (m mplsPathList) HasRule(rule Route) bool {
	_, found := m.findRule(&rule)
	return found
}

// findRule returns where the rule with the tunnel of rule is or would be
// inserted, and whether it is there.
func (m mplsPathList) findRule(rule *Route) (int, bool) {
	return slices.BinarySearchFunc(m.rules, rule, func(route Route, rule *Route) int {
		return compareTunnels(&route, rule)
	})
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

// Update records the path, replacing an earlier version of it, moves size
// by the change, and reports whether the published tunnels of the prefix
// changed.
func (m mplsPathList) Update(route Route, size *mplsSize) (mplsPathList, bool) {
	before := m.AppendBest(nil)
	key := newMPLSPathKey(route)
	if stored, ok := m.paths[key]; ok {
		size.RemoveRoute(stored.SourceID)
	}
	m.paths[key] = route
	size.AddRoute(route.SourceID)
	return m, size.AddPublished(before, m.AppendBest(nil))
}

// AppendBest appends the prefix's ECMP set to routes, one route per
// tunnel, ordered by destination and label.
//
// The set holds every path that ties for the best of the prefix. route-mpls
// tells tunnels apart by destination and label only, so of several paths
// reaching one tunnel the one with the lowest RD, then peer and GlobalID is
// kept. The rules join the set, each replacing the path of its tunnel.
//
// The tied paths and the rules are both ordered by tunnel, so one merge
// pass builds the set.
//
// The appended routes share their slices with the RIB, which replaces a
// stored route whole and never writes into them.
func (m mplsPathList) AppendBest(routes []Route) []Route {
	tied := m.tied()
	slices.SortFunc(tied, compareTunnelRoutes)

	rules := m.rules
	for idx, route := range tied {
		if idx > 0 && sameTunnel(tied[idx-1], route) {
			continue
		}
		for len(rules) > 0 && compareTunnels(&rules[0], route) < 0 {
			routes = append(routes, rules[0])
			rules = rules[1:]
		}
		if len(rules) > 0 && compareTunnels(&rules[0], route) == 0 {
			continue
		}
		routes = append(routes, *route)
	}
	return append(routes, rules...)
}

// tied returns every path that ties for the best of the prefix.
func (m mplsPathList) tied() []*Route {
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
	return tied
}

// AppendPaths appends every path of the prefix to paths, the published
// ones first, each group ordered by tunnel.
func (m mplsPathList) AppendPaths(paths []MPLSPath) []MPLSPath {
	start := len(paths)
	for _, route := range m.AppendBest(nil) {
		paths = append(paths, MPLSPath{Route: route, IsBest: true})
	}
	published := paths[start:]
	publishedKeys := make(map[mplsPathKey]struct{}, len(published))
	for _, path := range published {
		publishedKeys[newMPLSPathKey(path.Route)] = struct{}{}
	}
	for _, route := range m.paths {
		if _, ok := publishedKeys[newMPLSPathKey(route)]; !ok {
			paths = append(paths, MPLSPath{Route: route})
		}
	}
	slices.SortStableFunc(paths[start+len(published):], func(first MPLSPath, second MPLSPath) int {
		return compareTunnelRoutes(&first.Route, &second.Route)
	})
	return paths
}

// samePublished reports whether two ECMP sets of a prefix publish the same
// route-mpls rules. Any large community change counts, weight included,
// and so does any change to the tunnel of a manual rule.
func samePublished(first []Route, second []Route) bool {
	return slices.EqualFunc(first, second, func(first Route, second Route) bool {
		return sameTunnel(&first, &second) &&
			slices.Equal(first.LargeCommunities, second.LargeCommunities) &&
			sameRuleTunnel(first.Tunnel, second.Tunnel)
	})
}

// sameRuleTunnel reports whether two routes set the same source, weight
// and counter of their tunnel.
func sameRuleTunnel(first *MPLSTunnel, second *MPLSTunnel) bool {
	if first == nil || second == nil {
		return first == second
	}
	return *first == *second
}

// sameTunnel reports whether two routes reach the same route-mpls tunnel.
// An IPv4-mapped destination matches its IPv4 one.
func sameTunnel(first *Route, second *Route) bool {
	return first.NextHop.Unmap() == second.NextHop.Unmap() &&
		first.Label() == second.Label()
}

// compareTunnels orders routes by the tunnel they reach: destination, then
// label. An IPv4-mapped destination ranks with its IPv4 one.
func compareTunnels(first *Route, second *Route) int {
	return cmp.Or(
		first.NextHop.Unmap().Compare(second.NextHop.Unmap()),
		cmp.Compare(first.Label(), second.Label()),
	)
}

// compareTunnelRoutes orders routes by tunnel, then by the RD, peer and
// GlobalID that pick one path of a tunnel.
func compareTunnelRoutes(first *Route, second *Route) int {
	return cmp.Or(
		compareTunnels(first, second),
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

// LongestMatch returns the longest prefix covering addr with its paths, or
// false when no prefix covers it.
func (m *MPLSRIB) LongestMatch(addr netip.Addr) (netip.Prefix, []MPLSPath, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	prefix, list, ok := m.prefixes.Lookup(addr)
	if !ok {
		return netip.Prefix{}, nil, false
	}
	return prefix, list.AppendPaths(nil), true
}

// MPLSCount is the size of an MPLS RIB.
type MPLSCount struct {
	// Prefixes is the number of prefixes with a path.
	Prefixes int
	// Published is the number of tunnels the RIB publishes.
	Published int
	// Routes is the number of paths of each source.
	Routes map[RouteSourceID]int
}

// Count returns the size of the IPv4 prefixes, the IPv6 ones or both.
//
// It reads the size the RIB keeps up to date and never takes the RIB lock,
// so it answers at once whatever the size of the table and holds no writer
// back.
func (m *MPLSRIB) Count(ipv4 bool, ipv6 bool) MPLSCount {
	m.sizeMu.Lock()
	defer m.sizeMu.Unlock()

	count := MPLSCount{Routes: map[RouteSourceID]int{}}
	for family, include := range [2]bool{ipv4, ipv6} {
		if !include {
			continue
		}
		m.sizes[family].AddTo(&count)
	}
	return count
}

// size returns the size of the family of prefix. The caller holds sizeMu.
func (m *MPLSRIB) size(prefix netip.Prefix) *mplsSize {
	if prefix.Addr().Is4() {
		return &m.sizes[0]
	}
	return &m.sizes[1]
}

// UpdateRule records a manual rule, replacing the one with its destination
// and label, or withdraws that one when the rule is marked for removal.
//
// It reports false when a withdraw finds no rule with that destination and
// label, and true otherwise.
func (m *MPLSRIB) UpdateRule(rule Route) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sizeMu.Lock()
	defer m.sizeMu.Unlock()
	size := m.size(rule.Prefix)

	found := true
	changed := false
	if rule.ToRemove {
		found = false
		m.prefixes.UpdateOrDelete(
			rule.Prefix,
			func(list mplsPathList) (mplsPathList, bool) {
				found = list.HasRule(rule)
				list, changed = list.UpdateRule(rule, size)
				if list.IsEmpty() {
					size.RemovePrefix()
				}
				return list, list.IsEmpty()
			},
		)
	} else {
		m.prefixes.InsertOrUpdate(
			rule.Prefix,
			func() mplsPathList {
				changed = true
				size.AddPrefix(rule)
				return mplsPathList{
					paths: map[mplsPathKey]Route{},
					rules: []Route{rule},
				}
			},
			func(list mplsPathList) mplsPathList {
				list, changed = list.UpdateRule(rule, size)
				return list
			},
		)
	}

	if changed {
		m.touch()
	}
	return found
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
	m.sizeMu.Lock()
	defer m.sizeMu.Unlock()
	size := m.size(route.Prefix)

	changed := false
	if route.ToRemove {
		m.prefixes.UpdateOrDelete(
			route.Prefix,
			func(list mplsPathList) (mplsPathList, bool) {
				list, changed = list.Withdraw(route, size)
				if list.IsEmpty() {
					size.RemovePrefix()
				}
				return list, list.IsEmpty()
			},
		)
		return changed
	}

	m.prefixes.InsertOrUpdate(
		route.Prefix,
		func() mplsPathList {
			changed = true
			size.AddPrefix(route)
			return mplsPathList{
				paths: map[mplsPathKey]Route{newMPLSPathKey(route): route},
			}
		},
		func(list mplsPathList) mplsPathList {
			list, changed = list.Update(route, size)
			return list
		},
	)
	return changed
}
