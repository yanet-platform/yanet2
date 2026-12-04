package operator

import (
	"maps"
	"sync"

	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// MPLSRIBStore holds the operator's MPLS RIBs by route-mpls config name.
//
// It mirrors RIBStore: a FeedRIB stream fills the MPLS RIB of its own name
// with its VPN routes, and the first stream for a name creates it.
type MPLSRIBStore struct {
	mu   sync.RWMutex
	ribs map[string]*rib.MPLSRIB
	log  *zap.Logger
}

func newMPLSRIBStore(options ...ribStoreOption) *MPLSRIBStore {
	opts := newRIBStoreOptions()
	for _, o := range options {
		o(opts)
	}

	return &MPLSRIBStore{
		ribs: map[string]*rib.MPLSRIB{},
		log:  opts.Log,
	}
}

// Snapshot returns the MPLS RIBs by config name.
func (m *MPLSRIBStore) Snapshot() map[string]*rib.MPLSRIB {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make(map[string]*rib.MPLSRIB, len(m.ribs))
	maps.Copy(out, m.ribs)
	return out
}

// Get returns the MPLS RIB of the named config.
func (m *MPLSRIBStore) Get(name string) (*rib.MPLSRIB, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	ribRef, ok := m.ribs[name]
	return ribRef, ok
}

// GetOrCreate returns the MPLS RIB of the named config, creating an empty
// one first when there is none.
func (m *MPLSRIBStore) GetOrCreate(name string) *rib.MPLSRIB {
	m.mu.Lock()
	defer m.mu.Unlock()

	ribRef, ok := m.ribs[name]
	if !ok {
		m.log.Info("created new MPLS RIB",
			zap.String("name", name),
		)
		ribRef = rib.NewMPLSRIB(rib.WithLog(m.log))
		m.ribs[name] = ribRef
	}

	return ribRef
}
