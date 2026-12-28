//go:build linux && (amd64 || arm64)

package decision

import (
	"cmp"
	"math"
	"math/bits"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

const (
	sourceLanes = int(layout.AclSourceLanes)
	rankWords   = sourceLanes / 2
)

// Each destination and transport context selects a row of source classes.
// The original pages avoid expanding the product of rows and classes.
type sourceRow struct {
	ID         int
	Pages      []uint32
	Width      int
	Lane       int
	Default    uint32
	Exceptions int
	Edge       uint32
}

func (m sourceRow) Winner(low []uint32, column int) uint32 {
	return low[int(m.Pages[column/pageSize])+column%pageSize]
}

// A rank identifies sources with the same winners in every row of a group.
//
// The first class assigned a rank represents all its members when packing
// the row. A generation stamp lets successive passes reuse the index.
type sourcePartition struct {
	Ranks           []uint32
	Representatives []int
	low             []uint32
	keys            []uint64
	indices         []uint32
	seen            []uint32
	generation      uint32
}

// Refine distinguishes previously equal sources by their next winner.
// Full key comparison keeps the partition independent of hash collisions.
func (m *sourcePartition) Refine(row sourceRow) int {
	m.generation++
	if m.generation == 0 {
		clear(m.seen)
		m.generation++
	}
	mask := uint64(len(m.keys) - 1)
	count := 0
	for column, rank := range m.Ranks {
		key := uint64(rank)<<32 | uint64(row.Winner(m.low, column))
		slot := key * 0x9e3779b97f4a7c15 >> 32 & mask
		for m.seen[slot] == m.generation && m.keys[slot] != key {
			slot = (slot + 1) & mask
		}
		if m.seen[slot] != m.generation {
			m.seen[slot] = m.generation
			m.keys[slot] = key
			m.indices[slot] = uint32(count)
			m.Representatives[count] = column
			count++
		}
		m.Ranks[column] = m.indices[slot]
	}
	return count
}

type sourceGroup struct {
	First, End, Cut int
	Saving          int
}

// Order puts the ranks with the most exceptions first. This leaves long
// runs of default answers where the next sparse row can start.
func (m *sourcePartition) Order(rows []sourceRow, width int) []int {
	columns := slices.Clone(m.Representatives[:width])
	counts := make([]int, width)
	frequency := map[uint32]int{}
	for idx := range rows {
		row := &rows[idx]
		clear(frequency)
		peak := 0
		for _, column := range columns {
			winner := row.Winner(m.low, column)
			frequency[winner]++
			if frequency[winner] > peak {
				peak, row.Default = frequency[winner], winner
			}
		}
		row.Exceptions = width - peak
		for rank, column := range columns {
			if row.Winner(m.low, column) != row.Default {
				counts[rank]++
			}
		}
	}
	slices.SortStableFunc(columns, func(a, b int) int {
		return cmp.Compare(counts[m.Ranks[b]], counts[m.Ranks[a]])
	})
	for rank, column := range columns {
		m.indices[m.Ranks[column]] = uint32(rank)
	}
	for column, rank := range m.Ranks {
		m.Ranks[column] = m.indices[rank]
	}
	return columns
}

// Groups splits where two smaller rank sets save the most cells.
//
// After a split the left prefix counts and right suffix counts stay valid.
// A zero at the other boundary requests a fresh pass in that direction.
func (m *sourcePartition) Groups(rows []sourceRow) []sourceGroup {
	prefix := make([]int, len(rows))
	suffix := make([]int, len(rows))
	plan := func(first, end int) sourceGroup {
		if prefix[first] == 0 {
			clear(m.Ranks)
			for idx := first; idx < end; idx++ {
				prefix[idx] = m.Refine(rows[idx])
			}
		}
		if suffix[end-1] == 0 {
			clear(m.Ranks)
			for idx := end - 1; idx >= first; idx-- {
				suffix[idx] = m.Refine(rows[idx])
			}
		}
		width := prefix[end-1]
		group := sourceGroup{First: first, End: end}
		for cut := first + 1; cut < end; cut++ {
			saving := (width-prefix[cut-1])*(cut-first) + (width-suffix[cut])*(end-cut)
			if saving > group.Saving {
				group.Saving, group.Cut = saving, cut
			}
		}
		return group
	}
	groups := []sourceGroup{plan(0, len(rows))}
	for len(groups) < sourceLanes {
		best := 0
		for idx, group := range groups {
			if group.Saving > groups[best].Saving {
				best = idx
			}
		}
		group := groups[best]
		if group.Saving == 0 {
			break
		}
		suffix[group.Cut-1], prefix[group.Cut] = 0, 0
		groups[best] = plan(group.First, group.Cut)
		groups = append(groups, plan(group.Cut, group.End))
	}
	return groups
}

// overlaySources tries a smaller representation of the paged IPv6 tail.
//
// A source carries a vector of local ranks. The destination selects one
// rank and supplies the most frequent result. Only exceptions occupy slots.
// Keep the original pages if packing would cost more or exceed the budget.
func (m *Graph) overlaySources(original Graph, budget buildBudget) {
	columns := int(m.Classes[Source])
	stride := pageCount(m.Classes[Source])
	high, low := original.Levels[sourceHigh], original.Levels[sourceLow]
	count := len(high) / stride
	cells := original.Levels[destinationLow]
	// Each cell grows by one word. Require at least one word of net
	// savings and bound the work of each full partition pass.
	capacity := len(m.Levels[sourceHigh]) + len(m.Levels[sourceLow]) - len(cells) - columns*rankWords - 1
	if capacity <= 0 || count*columns > maxBuildBytes/wordBytes {
		return
	}
	capacity = min(capacity, math.MaxUint32/sourceLanes)
	// Account for the partition index, row plans, representatives, rank
	// vectors, scratch space and both occupancy bitsets before allocating.
	indexSize := 1 << bits.Len(uint(2*columns-1))
	workspace := indexSize*16 + count*128 + columns*(sourceLanes*8+rankWords*wordBytes+64)
	if budget.Reserve(workspace+2*len(cells)*wordBytes+capacity*5+64) != nil {
		return
	}
	partition := sourcePartition{
		Ranks:           make([]uint32, columns),
		Representatives: make([]int, columns),
		low:             low,
		keys:            make([]uint64, indexSize),
		indices:         make([]uint32, indexSize),
		seen:            make([]uint32, indexSize),
	}
	rows := make([]sourceRow, count)
	for idx := range rows {
		row := sourceRow{ID: idx, Pages: high[idx*stride:][:stride], Edge: math.MaxUint32}
		clear(partition.Ranks)
		row.Width = bits.Len(uint(partition.Refine(row) - 1))
		rows[idx] = row
	}
	// Group rows with similar numbers of winners before choosing cuts.
	slices.SortStableFunc(rows, func(a, b sourceRow) int { return cmp.Compare(a.Width, b.Width) })
	ranks := make([]uint32, columns*rankWords)
	var representatives [sourceLanes][]int
	maxWidth := 0
	for lane, group := range partition.Groups(rows) {
		clear(partition.Ranks)
		width := 0
		for idx := group.First; idx < group.End; idx++ {
			rows[idx].Lane = lane
			width = partition.Refine(rows[idx])
		}
		if width > math.MaxUint16 {
			return
		}
		maxWidth = max(maxWidth, width)
		representatives[lane] = partition.Order(rows[group.First:group.End], width)
		for column, rank := range partition.Ranks {
			ranks[column*rankWords+lane/2] |= rank << (16 * (lane % 2))
		}
	}
	rankBits := bits.Len(uint(maxWidth))
	table := overlayRows(rows, low, representatives[:], rankBits, capacity)
	if len(table) == 0 {
		return
	}
	descriptors := make([]uint32, 2*len(cells))
	for idx, offset := range cells {
		row := rows[int(offset)/stride]
		descriptors[2*idx], descriptors[2*idx+1] = row.Edge, row.Default
	}
	m.Levels[destinationLow] = descriptors
	m.Levels[sourceHigh], m.Levels[sourceLow] = ranks, table
	m.SourceRankBits = uint32(rankBits)
}
