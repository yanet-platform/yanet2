//go:build linux && (amd64 || arm64)

package decision

// Minimum takes the earlier winner for each suffix of two subgraphs.
// A pair shared by many parents is merged only once.
func (m *pageTable) Minimum(level int, left, right uint32) (uint32, error) {
	if left == right || right == emptySubtree {
		return left, nil
	}
	if left == emptySubtree {
		return right, nil
	}
	key := [2]uint32{min(left, right), max(left, right)}
	if offset, ok := m.merged[level][key]; ok {
		return offset, nil
	}
	if err := m.Budget.ReserveTemporary((len(key) + 1) * wordBytes); err != nil {
		return 0, err
	}
	store := &m.stores[level]
	first := store.Page(int(left))
	second := store.Page(int(right))
	merged := m.scratch[level]
	// Only the last level holds rule indices. Earlier levels contain
	// offsets whose numerical order says nothing about rule priority.
	if level == sourceLow {
		for idx := range first {
			merged[idx] = min(first[idx], second[idx])
		}
	} else {
		for idx := range first {
			offset, err := m.Minimum(level+1, first[idx], second[idx])
			if err != nil {
				return 0, err
			}
			merged[idx] = offset
		}
	}
	offset, err := m.intern(level, merged)
	if err != nil {
		return 0, err
	}
	m.merged[level][key] = offset
	return offset, nil
}
