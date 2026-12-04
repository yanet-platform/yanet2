package operator

import (
	"sync"
	"time"

	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// MPLSSnapshot is the desired MPLS state the gateways apply until the next
// build.
type MPLSSnapshot struct {
	// Tables maps each route-mpls config name to the best routes of its MPLS
	// RIB, the whole table that config publishes.
	Tables map[string][]rib.Route
}

// mplsRIBReader lists the MPLS RIBs by config name.
type mplsRIBReader interface {
	Snapshot() map[string]*rib.MPLSRIB
}

// MPLSSource builds the desired MPLS state: the best routes of every MPLS
// RIB, read apart from the L3 RIBs, so that only an MPLS change rebuilds
// it.
type MPLSSource struct {
	reader mplsRIBReader

	mu sync.Mutex
	// built holds every MPLS RIB as the last build saw it.
	built map[string]mplsBuild
}

// NewMPLSSource constructs an MPLSSource reading the MPLS RIBs from the
// supplied reader.
func NewMPLSSource(reader mplsRIBReader) *MPLSSource {
	return &MPLSSource{
		reader: reader,
	}
}

// mplsBuild is an MPLS RIB as a build saw it: its change time and the best
// routes read after it.
//
// A later build reuses the routes while the change time stays, so only a
// change to the MPLS routes selects them again. The snapshots share the
// routes and never modify them.
type mplsBuild struct {
	ChangedAt time.Time
	Routes    []rib.Route
}

// Build returns the current desired MPLS state.
//
// An empty state is still a state: it publishes nothing and succeeds, so
// the MPLS readiness of every gateway reports ready before any VPN route
// arrives.
func (m *MPLSSource) Build() MPLSSnapshot {
	ribs := m.filled()
	previous := m.lastBuilt()

	built := make(map[string]mplsBuild, len(ribs))
	tables := make(map[string][]rib.Route, len(ribs))
	for name, ribRef := range ribs {
		build := mplsBuild{ChangedAt: ribRef.ChangedAt()}
		if last, ok := previous[name]; ok && last.ChangedAt.Equal(build.ChangedAt) {
			build.Routes = last.Routes
		} else {
			build.Routes = ribRef.Best()
		}
		built[name] = build
		tables[name] = build.Routes
	}
	m.setBuilt(built)

	return MPLSSnapshot{Tables: tables}
}

// Changed reports whether an MPLS RIB changed since the last build,
// reported or not.
func (m *MPLSSource) Changed() bool {
	ribs := m.filled()

	m.mu.Lock()
	defer m.mu.Unlock()

	if len(ribs) != len(m.built) {
		return true
	}
	for name, ribRef := range ribs {
		build, ok := m.built[name]
		if !ok || !ribRef.ChangedAt().Equal(build.ChangedAt) {
			return true
		}
	}
	return false
}

// filled returns the MPLS RIBs that have held a route at some point.
//
// Every feed stream opens the MPLS RIB of its name, VPN routes or not, so
// one that never changed stands for no MPLS table at all and is left out.
// One that lost its last route stays in, so its table goes out empty.
func (m *MPLSSource) filled() map[string]*rib.MPLSRIB {
	ribs := m.reader.Snapshot()
	for name, ribRef := range ribs {
		if ribRef.ChangedAt().IsZero() {
			delete(ribs, name)
		}
	}
	return ribs
}

// lastBuilt returns the MPLS RIBs as the last build saw them.
func (m *MPLSSource) lastBuilt() map[string]mplsBuild {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.built
}

// setBuilt records the MPLS RIBs as the last build saw them.
func (m *MPLSSource) setBuilt(built map[string]mplsBuild) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.built = built
}
