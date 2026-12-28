//go:build linux && (amd64 || arm64)

package decision

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
)

// Each row owns a distinct base. A slot at base+rank tagged with rank
// must belong to this row, since subtracting its tag recovers the base.
//
// The two bitsets track occupied slots and assigned bases independently.
type rowOverlay struct {
	used, taken []uint64
	probes      int
}

// Place tests 64 candidate bases in parallel. Each exception rules out
// bases that would put it on top of a previously stored exception.
func (m *rowOverlay) Place(exceptions []int, size, width, capacity int) int {
	// Search the last 32 row widths. A permanent hole near the start
	// must not make every later row scan the entire table.
	start := max(0, size-32*width)
	limit := capacity - width
	for block := start / 64; block*64 <= limit; block++ {
		free := ^m.taken[block]
		for _, rank := range exceptions {
			m.probes--
			if m.probes < 0 {
				return -1
			}
			idx, shift := block+rank/64, uint(rank%64)
			free &^= m.used[idx]>>shift | m.used[idx+1]<<(64-shift)
			if free == 0 {
				break
			}
		}
		if free != 0 {
			base := block*64 + bits.TrailingZeros64(free)
			if base > limit {
				break
			}
			m.taken[block] |= free & -free
			for _, rank := range exceptions {
				slot := base + rank
				m.used[slot/64] |= 1 << (slot % 64)
			}
			return base
		}
	}
	return -1
}

// overlayRows packs dense rows first. Constant rows need only a default.
//
// Both the tag and the rule are biased by one, reserving zero for an
// empty tag and allowing an exception to encode a miss.
func overlayRows(rows []sourceRow, low []uint32, representatives [][]int, rankBits, capacity int) []uint32 {
	order := make([]int, len(rows))
	for idx := range rows {
		order[rows[idx].ID] = idx
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(rows[b].Exceptions, rows[a].Exceptions) })
	// Cap the search on dense inputs. A failed trial leaves the paged
	// representation intact.
	overlay := rowOverlay{
		used:   make([]uint64, capacity/64+2),
		taken:  make([]uint64, capacity/64+2),
		probes: 64 * capacity,
	}
	table := make([]uint32, capacity)
	size := 0
	var exceptions []int
	for _, idx := range order {
		row := &rows[idx]
		if row.Exceptions == 0 {
			break
		}
		columns := representatives[row.Lane]
		exceptions = exceptions[:0]
		for rank, column := range columns {
			if row.Winner(low, column) != row.Default {
				exceptions = append(exceptions, rank)
			}
		}
		base := overlay.Place(exceptions, size, len(columns), capacity)
		if base < 0 {
			return nil
		}
		row.Edge = uint32(base*sourceLanes + row.Lane)
		size = max(size, base+len(columns))
		for _, rank := range exceptions {
			value := row.Winner(low, columns[rank]) + 1
			if value > math.MaxUint32>>rankBits {
				return nil
			}
			table[base+rank] = value<<rankBits | uint32(rank+1)
		}
	}
	slices.SortFunc(rows, func(a, b sourceRow) int { return cmp.Compare(a.ID, b.ID) })
	return table[:size]
}
