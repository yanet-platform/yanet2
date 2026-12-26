//go:build linux && (amd64 || arm64)

package decision

import "math"

// A row starts at one level in the graph. Candidate lists identify work
// we can reuse before the row contents are known.
type rowBuilder struct {
	Level   int
	budget  *buildBudget
	build   func([]uint32) (uint32, error)
	offsets map[string]uint32
}

func (m *pageTable) Rows(level int, build func([]uint32) (uint32, error)) rowBuilder {
	return rowBuilder{Level: level, budget: &m.Budget, build: build, offsets: map[string]uint32{}}
}

// Offset reuses a completed row for an identical list of alternatives.
func (m *rowBuilder) Offset(active []uint32) (uint32, error) {
	// Only the address levels reserve a row of misses at offset zero.
	if len(active) == 0 && m.Level != portLevel {
		return emptySubtree, nil
	}
	key := bytesOf(active)
	if offset, ok := m.offsets[string(key)]; ok {
		return offset, nil
	}
	if err := m.budget.ReserveTemporary(len(key) + wordBytes); err != nil {
		return 0, err
	}
	offset, err := m.build(active)
	if err != nil {
		return 0, err
	}
	m.offsets[string(key)] = offset
	return offset, nil
}

func (m *pageTable) StorePorts() (uint32, error) {
	return m.intern(portLevel, m.Ports)
}

// StoreDestinations splits a row into pages of source row offsets.
// The unused tail of the last page always points at the empty row.
func (m *pageTable) StoreDestinations() (uint32, error) {
	offsets := m.scratch[destinationHigh]
	for idx := range offsets {
		page := m.Destinations[idx*pageSize:][:pageSize]
		offset, err := m.intern(destinationLow, page)
		if err != nil {
			return 0, err
		}
		offsets[idx] = offset
	}
	return m.intern(destinationHigh, offsets)
}

// BeginSources shares a page of wildcard winners across the whole row.
func (m *pageTable) BeginSources(fallback uint32) error {
	defaults := m.scratch[sourceLow]
	for idx := range defaults {
		defaults[idx] = fallback
	}
	shared, err := m.intern(sourceLow, defaults)
	if err != nil {
		return err
	}
	for idx := range m.scratch[sourceHigh] {
		m.scratch[sourceHigh][idx] = shared
	}
	return nil
}

// A private page has no offset until all its winners are known.
const pendingPage = math.MaxUint32

// UpdateSource takes a private copy only for pages with overrides.
func (m *pageTable) UpdateSource(source, ruleIndex uint32) {
	page, slot := int(source)/pageSize, int(source)%pageSize
	words := &m.leaves[page]
	if m.scratch[sourceHigh][page] != pendingPage {
		copy(words[:], m.scratch[sourceLow])
		m.scratch[sourceHigh][page] = pendingPage
	}
	words[slot] = min(words[slot], ruleIndex)
}

func (m *pageTable) StoreSources() (uint32, error) {
	offsets := m.scratch[sourceHigh]
	for idx, offset := range offsets {
		if offset != pendingPage {
			continue
		}
		page, err := m.intern(sourceLow, m.leaves[idx][:])
		if err != nil {
			return 0, err
		}
		offsets[idx] = page
	}
	return m.intern(sourceHigh, offsets)
}
