//go:build linux && (amd64 || arm64)

package decision

import "unsafe"

// Each field groups alternatives by the class set shared by the projection.
// Group zero holds the wildcards. Active lists only the other groups in use.
type field struct {
	Count      int
	Active     []*group
	groups     []group
	membership []uint32
}

type group struct {
	// A flipped group stores the classes it excludes in ascending order.
	Values    []uint32
	Flipped   bool
	Members   []uint32
	FirstRule uint32
}

// The projection reuses a slice for each group. A shorter view of the
// same backing array must still be treated as a different set.
type groupKey struct {
	First *uint32
	Count int
}

func (m *field) Init(axis int, count uint32, alternatives []Alternative, budget *buildBudget) error {
	m.Count = int(count)
	if err := m.index(axis, alternatives, budget); err != nil {
		return err
	}
	if m.membership == nil {
		return nil
	}

	// Each group can hold at most its original number of alternatives.
	// All branches reuse these slots in one shared buffer.
	sizeBytes := len(m.groups) * int(unsafe.Sizeof(int(0)))
	if err := budget.Reserve(sizeBytes); err != nil {
		return err
	}
	sizes := make([]int, len(m.groups))
	for _, id := range m.membership {
		sizes[id]++
	}
	members := make([]uint32, len(alternatives))
	m.Active = make([]*group, 0, len(m.groups)-1)
	for id, size := range sizes {
		m.groups[id].Members = members[:0:size]
		members = members[size:]
	}
	budget.Release(sizeBytes)
	return m.flipDense(budget)
}

func (m *field) index(axis int, alternatives []Alternative, budget *buildBudget) error {
	const entryBytes = int(unsafe.Sizeof(groupKey{})) + wordBytes
	const groupBytes = int(unsafe.Sizeof(group{}) + unsafe.Sizeof((*group)(nil)))
	ids := map[groupKey]uint32{}
	for idx := range alternatives {
		values := alternatives[idx].Match[axis]
		if values.IsAny() {
			continue
		}
		if m.membership == nil {
			// One group number and one member slot per alternative.
			if err := budget.ReserveTemporary(len(alternatives) * 2 * wordBytes); err != nil {
				return err
			}
			m.membership = make([]uint32, len(alternatives))
		}
		key := groupKey{First: unsafe.SliceData(values), Count: len(values)}
		id, ok := ids[key]
		if !ok {
			if err := budget.Reserve(entryBytes); err != nil {
				return err
			}
			if err := budget.ReserveTemporary(groupBytes); err != nil {
				return err
			}
			id = uint32(len(ids) + 1)
			ids[key] = id
		}
		m.membership[idx] = id
	}
	m.groups = make([]group, len(ids)+1)
	for idx, id := range m.membership {
		m.groups[id].Values = alternatives[idx].Match[axis]
	}
	budget.Release(len(ids) * entryBytes)
	return nil
}

// flipDense prepares each complement once, even when the input values
// are unsorted. Sparse groups continue to borrow their original slices.
func (m *field) flipDense(budget *buildBudget) error {
	var marks []bool
	for idx := range m.groups {
		side := &m.groups[idx]
		if len(side.Values) <= m.Count/2 {
			continue
		}
		if marks == nil {
			if err := budget.Reserve(m.Count); err != nil {
				return err
			}
			marks = make([]bool, m.Count)
		}
		missing := m.Count - len(side.Values)
		if err := budget.ReserveTemporary(missing * wordBytes); err != nil {
			return err
		}
		for _, value := range side.Values {
			marks[value] = true
		}
		side.Values = make([]uint32, 0, missing)
		for value, covered := range marks {
			if !covered {
				side.Values = append(side.Values, uint32(value))
			}
		}
		clear(marks)
		side.Flipped = true
	}
	budget.Release(len(marks))
	return nil
}

func (m *field) Wildcards() []uint32 {
	return m.groups[0].Members
}

// Select collects the active members of each group. Only the groups
// touched by the previous row need clearing.
func (m *field) Select(active []uint32) {
	if m.membership == nil {
		m.groups[0].Members = active
		return
	}
	m.groups[0].Members = m.groups[0].Members[:0]
	for _, side := range m.Active {
		side.Members = side.Members[:0]
	}
	m.Active = m.Active[:0]
	for _, idx := range active {
		id := m.membership[idx]
		side := &m.groups[id]
		if id != 0 && len(side.Members) == 0 {
			m.Active = append(m.Active, side)
		}
		side.Members = append(side.Members, idx)
	}
}
