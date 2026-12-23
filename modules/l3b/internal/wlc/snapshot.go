package wlc

import "slices"

// Snapshot returns independent copies of the selector geometry and statistics.
func (m *Selector) Snapshot() Snapshot {
	heads := make([][]uint32, len(m.heads))
	for idx := range heads {
		heads[idx] = slices.Clone(m.heads[idx])
	}
	return Snapshot{
		Heads: heads, Requested: slices.Clone(m.requested), Enabled: slices.Clone(m.enabled),
		Active: slices.Clone(m.active), Lookup: slices.Clone(m.lookup),
		Counts: slices.Clone(m.counts), InvalidCells: m.invalidCells,
	}
}

type Snapshot struct {
	Heads              [][]uint32
	Requested, Enabled []uint32
	Active             []uint64
	Lookup, Counts     []uint32
	InvalidCells       uint32
}

// WithStatistics keeps the geometry and supplies the prior counts checked on update.
func (m Selector) WithStatistics(counts []uint32, invalidCells uint32) *Selector {
	m.counts = slices.Clone(counts)
	m.invalidCells = invalidCells
	return &m
}

// Build prepares Make or Update without changing the last committed selector.
// Keys are canonical binary identities supplied in authored order.
func Build(previous *Selector, keys []string, weights []uint32) (*Selector, []uint32, error) {
	return BuildInto(previous, keys, weights, nil)
}
