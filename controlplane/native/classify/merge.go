//go:build linux && (amd64 || arm64)

package classify

import (
	"bytes"
	"hash/maphash"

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

// jointCursor substitutes equivalent outputs in place before reading
// the rows of an unpublished joint.
func jointCursor(table *layout.ValueTable, outputs []uint32) cellCursor {
	cells := cellSlice(&table.Values)
	if outputs != nil {
		for run := range sdk.VSliceExtents(cells) {
			for idx, value := range run {
				run[idx] = outputs[value]
			}
		}
	}
	return newCellCursor(cells)
}

type partition struct {
	Classes []uint32
	First   []uint32
}

// groupRows retains the first occurrence of each distinct row.
//
// A constant IPv6 row becomes a direct high-half answer and takes no
// table space. Hashes only select candidates for an exact comparison.
func groupRows(table *layout.ValueTable, outputs []uint32, ipv6 bool) (partition, [][]uint32) {
	cursor := jointCursor(table, outputs)
	result := partition{Classes: make([]uint32, table.VDim)}
	var rows [][]uint32
	index := newHashIndex()
	seed := maphash.MakeSeed()
	for idx := range result.Classes {
		row := cursor.Read(int(table.HDim))
		if ipv6 && len(row) > 0 && bytes.Equal(valueBytes(row[:len(row)-1]), valueBytes(row[1:])) {
			result.Classes[idx] = row[0]
			continue
		}
		key := valueBytes(row)
		hash := uint32(maphash.Bytes(seed, key))
		class := index.Find(hash, func(number uint32) bool {
			return bytes.Equal(key, valueBytes(rows[number]))
		})
		if class == none {
			class = index.Add(hash)
			rows = append(rows, row)
			result.First = append(result.First, uint32(idx))
		}
		if ipv6 {
			class |= Net6RowMark
		}
		result.Classes[idx] = class
	}
	return result, rows
}

// IntersectClasses returns the first input equivalent on every path.
//
// Each non-empty row must cover the same inputs in the same order.
// A difference in the current row splits off a new class, identified
// by the old representative and the new value.
func IntersectClasses(rows ...[]uint32) []uint32 {
	type split struct {
		First, Value uint32
	}
	var representatives []uint32
	splits := map[split]uint32{}
	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		if representatives == nil {
			representatives = make([]uint32, len(row))
		}
		clear(splits)
		for column, value := range row {
			previous := representatives[column]
			if row[previous] == value {
				continue
			}
			key := split{First: previous, Value: value}
			representative, ok := splits[key]
			if !ok {
				representative = uint32(column)
				splits[key] = representative
			}
			representatives[column] = representative
		}
	}
	return representatives
}

// numberColumns turns first occurrences into dense column numbers.
func numberColumns(representatives []uint32) partition {
	result := partition{Classes: representatives}
	for column, representative := range representatives {
		if uint32(column) == representative {
			result.Classes[column] = uint32(len(result.First))
			result.First = append(result.First, uint32(column))
		} else {
			result.Classes[column] = result.Classes[representative]
		}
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
	groups, _ := groupRows(table, outputs, false)
	return groups.Representatives()
}

// ColumnRepresentatives returns the first equivalent right input for
// each column. A supplied output map rewrites the unpublished joint in
// place before comparison.
func ColumnRepresentatives(table *layout.ValueTable, outputs []uint32) []uint32 {
	cursor := jointCursor(table, outputs)
	rows := make([][]uint32, table.VDim)
	for idx := range rows {
		rows[idx] = cursor.Read(int(table.HDim))
	}
	return IntersectClasses(rows...)
}

// MergeJoint merges interchangeable inputs of a network joint before
// publication. The output map names an original representative of each
// class. The returned maps renumber the two address lookups.
func MergeJoint(table *layout.ValueTable, outputs []uint32) ([]uint32, []uint32) {
	return compactJoint(table, outputs, false)
}

func compactJoint(table *layout.ValueTable, outputs []uint32, ipv6 bool) ([]uint32, []uint32) {
	vertical, rows := groupRows(table, outputs, ipv6)
	if len(vertical.First) == 0 {
		FreeJoin(table)
		return vertical.Classes, nil
	}
	horizontal := numberColumns(IntersectClasses(rows...))
	// Both sets of representatives are ascending, so the write cursor
	// can never overtake a cell that still needs to be read.
	cells := cellSlice(&table.Values)
	for number, row := range rows {
		if len(horizontal.First) != len(row) {
			for column, original := range horizontal.First {
				row[column] = row[original]
			}
		}
		rows[number] = row[:len(horizontal.First)]
	}
	commitSliceRows(newCellCursor(cells), rows)
	table.VDim, table.HDim = uint32(len(vertical.First)), uint32(len(horizontal.First))
	sdk.TruncateVSlice(table.MemoryContext.Get(), cells, uint64(table.VDim)*uint64(table.HDim))
	return vertical.Classes, horizontal.Classes
}

// ProjectColumns resolves a pair of joins from the context and right
// class alone whenever all left classes yield the same result.
//
// Each context row starts with the number of direct answers. Each
// following cell holds the common result for its column or an all-ones
// sentinel when the lookup must continue through the original joins.
func ProjectColumns(pairs, outer, table *layout.ValueTable, entity *layout.CpEntity, name string) error {
	if pairs.VDim == 0 || pairs.HDim == none {
		return ErrInvalidRule
	}
	rows, err := initValueTable(table, entity, leafName(name, "table"), outer.VDim, pairs.HDim+1)
	if err != nil {
		*table = layout.ValueTable{}
		return err
	}

	projections := make([][]uint32, outer.VDim)
	contexts := jointCursor(outer, nil)
	for idx := range projections {
		projections[idx] = contexts.Read(int(outer.HDim))
	}
	cursor := jointCursor(pairs, nil)
	// Only changes in a column can disprove a direct answer. Compare
	// adjacent rows before projecting through each context.
	var previous []uint32
	for left := range pairs.VDim {
		values := cursor.Read(int(pairs.HDim))
		for right, pair := range values {
			if pair >= outer.HDim {
				FreeJoin(table)
				return ErrInvalidRule
			}
			if left != 0 && previous[right] == pair {
				continue
			}
			for idx, row := range rows {
				answer := &row[right+1]
				if left == 0 {
					*answer = projections[idx][pair]
					row[0]++
				} else if *answer != none && *answer != projections[idx][pair] {
					*answer = none
					row[0]--
				}
			}
		}
		previous = values
	}
	commitSliceRows(newCellCursor(cellSlice(&table.Values)), rows)
	return nil
}
