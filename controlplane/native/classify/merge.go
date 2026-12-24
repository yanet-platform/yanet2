//go:build linux && (amd64 || arm64)

package classify

import (
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
)

// RuleClasses borrows the stored row numbers of the left inputs. Equal
// numbers imply equal first rules, including misses, for every right input.
func RuleClasses(table *layout.RuleTable) []uint32 {
	cursor := newCellCursor(cellSlice(&table.Cells))
	return cursor.Read(int(table.VDim))
}

// Read borrows a contiguous run, copying only across extent boundaries.
func (m *cellCursor) Read(count int) []uint32 {
	run := m.Next(count)
	if len(run) == count {
		return run
	}
	cells := make([]uint32, count)
	for filled := copy(cells, run); filled < count; {
		filled += copy(cells[filled:], m.Next(count-filled))
	}
	return cells
}

// jointRows borrows the rows of an unpublished joint, substituting
// equivalent outputs in place when a mapping is supplied.
func jointRows(table *layout.ValueTable, outputs []uint32) [][]uint32 {
	cells := cellSlice(&table.Values)
	if outputs != nil {
		for run := range sdk.VSliceExtents(cells) {
			for idx, value := range run {
				run[idx] = outputs[value]
			}
		}
	}
	cursor := newCellCursor(cells)
	rows := make([][]uint32, table.VDim)
	for idx := range rows {
		rows[idx] = cursor.Read(int(table.HDim))
	}
	return rows
}

type partition struct {
	Classes []uint32
	First   []uint32
}

// groupRows numbers equal rows in order of appearance. A constant IPv6
// row becomes a direct high-half answer and takes no table space.
func groupRows(rows [][]uint32, ipv6 bool) partition {
	result := partition{Classes: make([]uint32, len(rows))}
	index := newHashIndex()
	for idx, row := range rows {
		if ipv6 && len(row) > 0 && slices.Equal(row[:len(row)-1], row[1:]) {
			result.Classes[idx] = row[0]
			continue
		}
		var hash uint32
		for _, value := range row {
			hash = mergeHash(hash, value)
		}
		class := index.Find(hash, func(number uint32) bool {
			return slices.Equal(row, rows[result.First[number]])
		})
		if class == none {
			class = index.Add(hash)
			result.First = append(result.First, uint32(idx))
		}
		if ipv6 {
			class |= Net6RowMark
		}
		result.Classes[idx] = class
	}
	return result
}

// groupColumns hashes in row order to keep the large tables cache friendly.
// Only representative rows can distinguish two columns.
func groupColumns(rows [][]uint32, first []uint32) partition {
	hashes := make([]uint32, len(rows[0]))
	for _, idx := range first {
		for column, value := range rows[idx] {
			hashes[column] = mergeHash(hashes[column], value)
		}
	}
	result := partition{Classes: make([]uint32, len(hashes))}
	index := newHashIndex()
	for column, hash := range hashes {
		class := index.Find(hash, func(number uint32) bool {
			other := result.First[number]
			for _, idx := range first {
				if rows[idx][column] != rows[idx][other] {
					return false
				}
			}
			return true
		})
		if class == none {
			class = index.Add(hash)
			result.First = append(result.First, uint32(column))
		}
		result.Classes[column] = class
	}
	return result
}

// Representatives replaces compact numbers with the original inputs
// so the downstream table keeps its existing numbering.
func (m partition) Representatives() []uint32 {
	for idx, class := range m.Classes {
		m.Classes[idx] = m.First[class]
	}
	return m.Classes
}

// RowRepresentatives returns the first equivalent left input for each
// row of an unpublished joint. A supplied output map rewrites the joint
// in place before comparison.
func RowRepresentatives(table *layout.ValueTable, outputs []uint32) []uint32 {
	return groupRows(jointRows(table, outputs), false).Representatives()
}

// ColumnRepresentatives returns the first equivalent right input for
// each column. A supplied output map rewrites the unpublished joint in
// place before comparison.
func ColumnRepresentatives(table *layout.ValueTable, outputs []uint32) []uint32 {
	rows := jointRows(table, outputs)
	groups := groupColumns(rows, groupRows(rows, false).First)
	return groups.Representatives()
}

// MergeJoint merges interchangeable inputs of a network joint before
// publication. The output map names an original representative of each
// class. The returned maps renumber the two address lookups.
func MergeJoint(table *layout.ValueTable, outputs []uint32) ([]uint32, []uint32) {
	return compactJoint(table, outputs, false)
}

func compactJoint(table *layout.ValueTable, outputs []uint32, ipv6 bool) ([]uint32, []uint32) {
	rows := jointRows(table, outputs)
	vertical := groupRows(rows, ipv6)
	if len(vertical.First) == 0 {
		FreeJoin(table)
		return vertical.Classes, nil
	}
	horizontal := groupColumns(rows, vertical.First)
	// Both sets of representatives are ascending, so the write cursor
	// can never overtake a cell that still needs to be read.
	cells := cellSlice(&table.Values)
	for number, idx := range vertical.First {
		row := rows[idx]
		if len(horizontal.First) != len(row) {
			for column, original := range horizontal.First {
				row[column] = row[original]
			}
		}
		rows[number] = row[:len(horizontal.First)]
	}
	commitSliceRows(newCellCursor(cells), rows[:len(vertical.First)])
	table.VDim, table.HDim = uint32(len(vertical.First)), uint32(len(horizontal.First))
	sdk.TruncateVSlice(table.MemoryContext.Get(), cells, uint64(table.VDim)*uint64(table.HDim))
	return vertical.Classes, horizontal.Classes
}
