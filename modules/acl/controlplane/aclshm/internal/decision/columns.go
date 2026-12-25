//go:build linux && (amd64 || arm64)

package decision

import "slices"

// Each axis reuses a single buffer for its class lists. A child reads
// the parent's candidates while writing into its own buffer.
type ruleColumns struct {
	Offsets []int
	Items   []uint32
	Common  []uint32
}

// Group lists the candidates for each class, keeping wildcards separate.
func (m *ruleColumns) Group(rules []Rule, axis int, active []uint32) {
	clear(m.Offsets)
	m.Common = slices.Grow(m.Common[:0], len(active))
	for _, idx := range active {
		values := rules[idx].Match[axis]
		if values == nil {
			m.Common = append(m.Common, idx)
			continue
		}
		for _, column := range values {
			m.Offsets[column]++
		}
	}
	for column := range m.Count() {
		m.Offsets[column+1] += m.Offsets[column]
	}
	count := m.Offsets[m.Count()]
	m.Items = slices.Grow(m.Items[:0], count)[:count]

	// Filling backwards turns each end into its start and keeps rule order.
	for _, idx := range slices.Backward(active) {
		for _, column := range rules[idx].Match[axis] {
			m.Offsets[column]--
			m.Items[m.Offsets[column]] = idx
		}
	}
}

func (m *ruleColumns) Count() int {
	return len(m.Offsets) - 1
}

func (m *ruleColumns) Get(column int) []uint32 {
	return m.Items[m.Offsets[column]:m.Offsets[column+1]]
}
