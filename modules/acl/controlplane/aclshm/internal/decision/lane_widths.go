//go:build linux && (amd64 || arm64)

package decision

import "math/bits"

// Count columns per winner, including misses, with one lookup per run.
func mostFrequent(row []uint32, counts map[uint32]int) uint32 {
	clear(counts)
	var common uint32
	largest := 0
	for start := 0; start < len(row); {
		winner := row[start]
		end := start + 1
		for end < len(row) && row[end] == winner {
			end++
		}
		count := counts[winner] + (end - start)
		counts[winner] = count
		if count > largest {
			common, largest = winner, count
		}
		start = end
	}
	return common
}

// Each set bit ends a run of equal answers. All rows pointing at a page
// share its boundaries, including the end of the last run.
type pageEnds [pageSize / bits.UintSize]uint

func indexPageEnds(pages []uint32) []pageEnds {
	ends := make([]pageEnds, len(pages)/pageSize)
	for idx := range ends {
		page := pages[idx*pageSize:][:pageSize]
		for slot, winner := range page {
			if slot+1 == len(page) || winner != page[slot+1] {
				ends[idx][slot/bits.UintSize] |= 1 << (slot % bits.UintSize)
			}
		}
	}
	return ends
}

// Cut scores need only the number of distinct columns. Two sources
// identical across all rows also agree on every prefix and suffix.
//
// Counting on the original pages preserves runs and gives the same
// widths as projecting each row onto the global representatives.
type laneWidths struct {
	source addressRows
	ends   []pageEnds
	common []uint32
	limit  int

	row     uint32
	columns []uint32
	classes []widthClass
	free    []uint32
	splits  map[uint64]uint32
}

// Most classes split off just one winner per row. Keep that split
// beside the class size and look up only additional winners in the map.
type widthClass struct {
	Size   uint32
	Row    uint32
	Winner uint32
	Next   uint32
}

func newLaneWidths(source addressRows, common []uint32, width, limit int) laneWidths {
	// During a split, old and new classes can coexist. Each set has
	// at most the global width, and every live class owns a column.
	capacity := min(width, 2*limit)
	return laneWidths{
		source:  source,
		ends:    indexPageEnds(source.Pages),
		common:  common,
		limit:   limit,
		columns: make([]uint32, width),
		classes: make([]widthClass, capacity),
		free:    make([]uint32, capacity-1),
		splits:  map[uint64]uint32{},
	}
}

// Reset puts all sources in one class before a new scan.
func (m *laneWidths) Reset() {
	m.row = 0
	clear(m.columns)
	clear(m.classes)
	m.classes[0].Size = uint32(len(m.columns))
	m.free = m.free[:len(m.classes)-1]
	for idx := range m.free {
		m.free[idx] = uint32(idx + 1)
	}
}

// Refine leaves the most frequent winner in each original class and
// splits off only the runs that have another answer.
func (m *laneWidths) Refine(idx int) int {
	if len(m.classes)-len(m.free) == m.limit {
		return m.limit
	}
	m.row++
	clear(m.splits)
	row := m.source.Directory[idx*m.source.Width:][:m.source.Width]
	for page, offset := range row {
		base := page * pageSize
		columns := m.columns[base:min(base+pageSize, len(m.columns))]
		m.refinePage(columns, int(offset), m.common[idx])
	}
	return len(m.classes) - len(m.free)
}

func (m *laneWidths) refinePage(columns []uint32, offset int, common uint32) {
	page := m.source.Pages[offset:][:pageSize]
	start := 0
	for word, mask := range m.ends[offset/pageSize] {
		for mask != 0 {
			end := word*bits.UintSize + bits.TrailingZeros(mask) + 1
			if winner := page[start]; winner != common {
				m.split(columns[start:min(end, len(columns))], winner)
			}
			if end >= len(columns) {
				return
			}
			start = end
			mask &= mask - 1
		}
	}
}

func (m *laneWidths) takeClass() uint32 {
	last := len(m.free) - 1
	next := m.free[last]
	m.free = m.free[:last]
	return next
}

// A last member with a new winner keeps the old class number.
//
// If it joins an existing split, the empty class can be reused immediately
// because each column moves at most once in this row.
func (m *laneWidths) split(columns []uint32, winner uint32) {
	for idx, number := range columns {
		class := &m.classes[number]
		var next uint32
		switch {
		case class.Row != m.row:
			if class.Size == 1 {
				continue
			}
			next = m.takeClass()
			class.Row, class.Winner, class.Next = m.row, winner, next
		case class.Winner == winner:
			next = class.Next
		default:
			key := uint64(number)<<32 | uint64(winner)
			var ok bool
			next, ok = m.splits[key]
			if !ok {
				if class.Size == 1 {
					continue
				}
				next = m.takeClass()
				m.splits[key] = next
			}
		}
		columns[idx] = next
		m.classes[next].Size++
		class.Size--
		if class.Size == 0 {
			m.free = append(m.free, number)
		}
	}
}
