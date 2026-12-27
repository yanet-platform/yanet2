//go:build linux && (amd64 || arm64)

package decision

import (
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
)

// A column starts with the dense groups. Each entry in its list toggles
// one group, adding a sparse match or removing a dense one.
type columns struct {
	field
	Offsets    []int
	base       []uint32
	items      []uint32
	scratch    []uint32
	candidates []uint32
}

func (m *compiler) partition(axis int, active []uint32) (*columns, error) {
	lists := &m.columns[axis]
	lists.Select(active)
	if err := lists.Paint(len(active), &m.pages.Budget); err != nil {
		return nil, err
	}
	return lists, nil
}

// Paint numbers groups in their order of appearance in this row.
// A group paints its smaller side once for all its members.
func (m *columns) Paint(count int, budget *buildBudget) error {
	if err := m.reserve(count, budget); err != nil {
		return err
	}
	clear(m.Offsets)
	m.base = m.base[:0]
	for pos, side := range m.Active {
		if side.Flipped {
			m.base = append(m.base, uint32(pos))
		}
		for _, column := range side.Values {
			m.Offsets[column]++
		}
	}
	for column := range m.Count {
		m.Offsets[column+1] += m.Offsets[column]
	}

	// Filling backwards turns each end into its start and keeps input order.
	for pos, side := range slices.Backward(m.Active) {
		for _, column := range side.Values {
			m.Offsets[column]--
			m.items[m.Offsets[column]] = uint32(pos)
		}
	}
	return nil
}

// Charge retained capacity before walking the class lists. Siblings reuse
// the same buffers, but each field needs its own while a child is filling.
func (m *columns) reserve(count int, budget *buildBudget) error {
	if len(m.Active) == 0 {
		return nil
	}
	var changes, dense int
	for _, side := range m.Active {
		changes += len(side.Values)
		if side.Flipped {
			dense++
		}
	}
	if err := reserveWords(&m.items, changes, budget); err != nil {
		return err
	}
	if err := reserveWords(&m.candidates, count, budget); err != nil {
		return err
	}
	if dense == 0 {
		return nil
	}
	if err := reserveWords(&m.base, dense, budget); err != nil {
		return err
	}
	return reserveWords(&m.scratch, len(m.Active), budget)
}

func reserveWords(words *[]uint32, count int, budget *buildBudget) error {
	if growth := count - cap(*words); growth > 0 {
		if err := budget.ReserveTemporary(growth * wordBytes); err != nil {
			return err
		}
		*words = make([]uint32, count)
	}
	return nil
}

func (m *columns) changes(column int) []uint32 {
	return m.items[m.Offsets[column]:m.Offsets[column+1]]
}

// SameAsPrevious compares just the changes. The base is shared by the row.
func (m *columns) SameAsPrevious(column int) bool {
	return column > 0 && slices.Equal(m.changes(column-1), m.changes(column))
}

// Candidates expands only the groups of a column that needs a new answer.
// The root includes wildcard members here. Later rows merge them separately.
func (m *columns) Candidates(column int, common []uint32) []uint32 {
	positions := classify.SymmetricDifference(m.scratch, m.base, m.changes(column))
	if len(positions) == 0 {
		return common
	}
	if len(positions) == 1 && len(common) == 0 {
		return m.Active[positions[0]].Members
	}
	out := append(m.candidates[:0], common...)
	for _, pos := range positions {
		out = append(out, m.Active[pos].Members...)
	}
	return out
}
