package operator

import (
	"sync"
	"time"

	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// MPLSSnapshot is the desired MPLS state.
type MPLSSnapshot struct {
	// Tables maps each route-mpls config name to its whole table.
	Tables map[string][]rib.Route
}

type mplsRIBReader interface {
	Snapshot() map[string]*rib.MPLSRIB
}

// MPLSSource builds the desired MPLS state from the MPLS RIBs.
type MPLSSource struct {
	reader mplsRIBReader

	mu    sync.Mutex
	built map[string]mplsBuild
}

// NewMPLSSource returns an MPLSSource reading the MPLS RIBs from reader.
func NewMPLSSource(reader mplsRIBReader) *MPLSSource {
	return &MPLSSource{
		reader: reader,
	}
}

// mplsBuild is an MPLS RIB as the last build saw it.
//
// A later build reuses Routes while ChangedAt stays. The snapshots share
// them and never modify them.
type mplsBuild struct {
	ChangedAt time.Time
	Routes    []rib.Route
}

// Build returns the current desired MPLS state.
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

// Changed reports whether an MPLS RIB changed since the last build.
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

// filled returns the MPLS RIBs that have ever held a route.
//
// Every feed stream opens an MPLS RIB, VPN routes or not, so one that never
// changed means no table. One that lost its last route stays in, so its
// table goes out empty and the withdrawn tunnels leave the dataplane.
func (m *MPLSSource) filled() map[string]*rib.MPLSRIB {
	ribs := m.reader.Snapshot()
	for name, ribRef := range ribs {
		if ribRef.ChangedAt().IsZero() {
			delete(ribs, name)
		}
	}
	return ribs
}

func (m *MPLSSource) lastBuilt() map[string]mplsBuild {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.built
}

func (m *MPLSSource) setBuilt(built map[string]mplsBuild) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.built = built
}
