//go:build linux && (amd64 || arm64)

package decision

import "slices"

// Columns hold indices into the alternatives. Wildcards are stored once,
// separately from the contiguous list of indices for each class.
type columns struct {
	Offsets []int
	Items   []uint32
	Common  []uint32
}

// partition groups the active alternatives by the classes they cover.
func (m *compiler) partition(axis int, active []uint32) (*columns, error) {
	lists := &m.columns[axis]
	var count int
	for _, idx := range active {
		count += len(m.alternatives[idx].Match[axis])
	}
	// Charge the retained capacity before expanding the lists. Siblings
	// reuse it, but a second axis still needs a separate allocation.
	if growth := count - cap(lists.Items); growth > 0 {
		if err := m.pages.Budget.ReserveTemporary(growth * wordBytes); err != nil {
			return nil, err
		}
		lists.Items = make([]uint32, count)
	}

	clear(lists.Offsets)
	lists.Common = slices.Grow(lists.Common[:0], len(active))
	for _, idx := range active {
		values := m.alternatives[idx].Match[axis]
		if values.IsAny() {
			lists.Common = append(lists.Common, idx)
			continue
		}
		for _, column := range values {
			lists.Offsets[column]++
		}
	}
	for column := range lists.Count() {
		lists.Offsets[column+1] += lists.Offsets[column]
	}

	// Filling backwards turns each end into its start and keeps input order.
	for _, idx := range slices.Backward(active) {
		for _, column := range m.alternatives[idx].Match[axis] {
			lists.Offsets[column]--
			lists.Items[lists.Offsets[column]] = idx
		}
	}
	return lists, nil
}

func (m *columns) Count() int {
	return len(m.Offsets) - 1
}

func (m *columns) Specific(column int) []uint32 {
	return m.Items[m.Offsets[column]:m.Offsets[column+1]]
}

// Candidates borrows the unused tail of the wildcard buffer. The root
// consumes the result before asking for the next column on this axis.
func (m *columns) Candidates(column int) []uint32 {
	return append(m.Common, m.Specific(column)...)
}
