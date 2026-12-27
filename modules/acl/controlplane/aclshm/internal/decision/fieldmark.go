//go:build linux && (amd64 || arm64)

package decision

import (
	"fmt"
	"math"
	"math/bits"
)

// Fieldmark packs the destination step of a compiled graph.
//
// A row represents all fields through the destination port. Two rows can
// share a rank for a group of destinations precisely when they lead to
// the same source row for every destination in that group. Each port
// stores the ranks in a 128-bit mark. Each destination selects its own
// field of the mark and a column of source row offsets.
func (m Graph) Fieldmark() (Graph, error) {
	if m.fieldmark {
		return m, nil
	}
	budget := buildBudget{limit: maxBuildBytes, remaining: maxBuildBytes}
	for _, words := range m.Levels {
		if err := budget.Reserve(len(words) * wordBytes); err != nil {
			return Graph{}, err
		}
	}
	width := pageCount(m.Classes[Destination])
	rows := len(m.Levels[destinationHigh]) / width
	columns := int(m.Classes[Destination])
	ports := m.Levels[portLevel]
	if err := budget.Reserve((4*len(ports) + 2*columns) * wordBytes); err != nil {
		return Graph{}, err
	}

	// Bound the number of candidate cuts, not the number of destinations.
	// Refining whole blocks avoids a temporary rows-by-columns matrix.
	const maxBlocks = 128
	step := max(16, (columns+maxBlocks-1)/maxBlocks)
	count := (columns + step - 1) / step
	if err := budget.Reserve((count + 6) * rows * wordBytes); err != nil {
		return Graph{}, err
	}
	builder := markBuilder{
		directory: m.Levels[destinationHigh],
		pages:     m.Levels[destinationLow],
		stride:    width,
		column:    make([]uint32, rows),
		ranks:     make([]uint32, rows),
		pairs:     make(map[uint64]uint32, rows),
	}
	plan := builder.Plan(columns, step)
	if err := budget.Reserve(int(plan.Cells) * wordBytes); err != nil {
		return Graph{}, fmt.Errorf("fieldmark needs %d cells: %w", plan.Cells, err)
	}
	marks, tags, cells := builder.Encode(plan, columns)
	packed := make([]uint32, 4*len(ports))
	for idx, offset := range ports {
		mark := marks[int(offset)/width]
		packed[idx*4] = uint32(mark[0])
		packed[idx*4+1] = uint32(mark[0] >> 32)
		packed[idx*4+2] = uint32(mark[1])
		packed[idx*4+3] = uint32(mark[1] >> 32)
	}
	m.Levels[portLevel] = packed
	m.Levels[destinationHigh] = tags
	m.Levels[destinationLow] = cells
	m.fieldmark = true
	return m, nil
}

type markBuilder struct {
	directory, pages []uint32
	stride           int
	column, ranks    []uint32
	pairs            map[uint64]uint32
}

func (m *markBuilder) readColumn(destination int) []uint32 {
	for row := range m.column {
		page := m.directory[row*m.stride+destination/pageSize]
		m.column[row] = m.pages[int(page)+destination%pageSize]
	}
	return m.column
}

// refine numbers exact pairs in order of first appearance. Equality of
// the resulting ranks means equality on both input partitions.
func (m *markBuilder) refine(ranks, column []uint32) int {
	clear(m.pairs)
	for idx, value := range column {
		pair := uint64(ranks[idx])<<32 | uint64(value)
		rank, ok := m.pairs[pair]
		if !ok {
			rank = uint32(len(m.pairs))
			m.pairs[pair] = rank
		}
		ranks[idx] = rank
	}
	return len(m.pairs)
}

type markGroup struct {
	Start, End   int
	Shift, Width int
}

type markPlan struct {
	Cells  uint64
	Groups []markGroup
}

// A group occupies one contiguous field of a 64-bit word. Start the
// next word when the field would straddle the boundary.
func fieldStart(used, width int) int {
	if width == 0 {
		return 0
	}
	if used < 64 && used+width > 64 {
		return 64
	}
	return used
}

// Plan finds the cheapest partition at block boundaries. A group costs
// one cell per destination and distinct rank. A single group always fits
// the mark, but may need as many cells as the original rectangle.
func (m *markBuilder) Plan(columns, step int) markPlan {
	count := (columns + step - 1) / step
	blocks := make([][]uint32, count)
	for idx := range blocks {
		block := make([]uint32, len(m.ranks))
		for destination := idx * step; destination < min((idx+1)*step, columns); destination++ {
			if m.refine(block, m.readColumn(destination)) == len(block) {
				break
			}
		}
		blocks[idx] = block
	}

	type path struct {
		Cost                   uint64
		Start, Previous, Width int
	}
	paths := make([][129]path, count+1)
	for end := 1; end <= count; end++ {
		for used := range paths[end] {
			paths[end][used].Cost = math.MaxUint64
		}
	}
	for start := range blocks {
		clear(m.ranks)
		distinct := 1
		for end := start + 1; end <= count; end++ {
			if distinct < len(m.ranks) {
				distinct = m.refine(m.ranks, blocks[end-1])
			}
			width := bits.Len(uint(distinct - 1))
			cells := uint64(min(end*step, columns)-start*step) * uint64(distinct)
			for used, prior := range paths[start] {
				if prior.Cost == math.MaxUint64 {
					continue
				}
				next := max(used, fieldStart(used, width)+width)
				if next <= 128 && prior.Cost+cells < paths[end][next].Cost {
					paths[end][next] = path{prior.Cost + cells, start, used, width}
				}
			}
		}
	}
	best := 0
	for used, entry := range paths[count] {
		if entry.Cost < paths[count][best].Cost {
			best = used
		}
	}
	plan := markPlan{Cells: paths[count][best].Cost}
	for end := count; end > 0; {
		entry := paths[end][best]
		plan.Groups = append(plan.Groups, markGroup{
			Start: entry.Start * step, End: min(end*step, columns),
			Shift: fieldStart(entry.Previous, entry.Width), Width: entry.Width,
		})
		end, best = entry.Start, entry.Previous
	}
	return plan
}

// A tag holds a 51-bit column offset, a six-bit width and a seven-bit
// bit position. A zero width denotes a constant column.
func (m *markBuilder) Encode(plan markPlan, columns int) ([][2]uint64, []uint32, []uint32) {
	marks := make([][2]uint64, len(m.ranks))
	tags := make([]uint32, 2*columns)
	cells := make([]uint32, 0, plan.Cells)
	for _, group := range plan.Groups {
		clear(m.ranks)
		distinct := 1
		for destination := group.Start; destination < group.End; destination++ {
			distinct = m.refine(m.ranks, m.readColumn(destination))
		}
		for row, rank := range m.ranks {
			marks[row][group.Shift/64] |= uint64(rank) << (group.Shift % 64)
		}
		for destination := group.Start; destination < group.End; destination++ {
			base := len(cells)
			tag := uint64(base)<<13 | uint64(group.Width)<<7 | uint64(group.Shift)
			tags[2*destination], tags[2*destination+1] = uint32(tag), uint32(tag>>32)
			cells = cells[:base+distinct]
			for row, value := range m.readColumn(destination) {
				cells[base+int(m.ranks[row])] = value
			}
		}
	}
	return marks, tags, cells
}
