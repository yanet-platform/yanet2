//go:build linux && (amd64 || arm64)

package classify

import (
	"bytes"
	"fmt"
	"slices"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// JoinRules joins the stage, its region values the rows, with the right
// one, its values the columns, into a rule table of the first member
// rule of every cell.
//
// A member rule with a group on both sides belongs to the pair of its
// groups, pairs numbered by first appearance. A cell takes the first
// rule of the pairs covering it, or InvalidRule. Equal rows are stored
// once, numbered by first appearance, and the class map gives every row
// its stored one. The table takes a child memory context of the entity's
// named name, and its map and then its stored rows one virtual slice of the
// entity, which owns the table. A failure frees the table and leaves it
// zeroed.
//
// The count of the distinct rows is known only once every row is joined,
// so the join takes two passes. The first numbers the rows and keeps the
// first value of each stored one. The second builds the slice, copies the
// class map in and paints each row of a first value in place after it, as
// Join writes a value table.
func (m *Stage) JoinRules(right *Stage, members []bool, table *layout.RuleTable, entity *layout.CpEntity, name string) error {
	if len(right.ruleGroups) != len(m.ruleGroups) || len(members) != len(m.ruleGroups) {
		return fmt.Errorf(
			"the stages group %d and %d rules of %d members: %w",
			len(m.ruleGroups), len(right.ruleGroups), len(members), ErrInvalidRule,
		)
	}
	*table = layout.RuleTable{}
	vDim, hDim := m.maxValue+1, right.maxValue+1
	tableContext := shmalloc.AllocNode[layout.MemoryContext](&entity.MemoryContext, 0)
	if tableContext == nil {
		return fmt.Errorf("rule table %q of %d by %d: memory context: %w", name, vDim, hDim, shmalloc.ErrNoMemory)
	}
	build := sdk.ForEntity(entity).InitChild(tableContext, name)
	table.MemoryContext.Set(tableContext)
	table.VDim = vDim
	table.HDim = hDim

	painter := m.newRulePainter(right, members)
	firstValues, classMap := painter.Number()
	if err := commitRuleTable(build, table, painter, firstValues, classMap); err != nil {
		FreeRuleTable(table)
		return fmt.Errorf("rule table %q of %d by %d with %d stored rows: %w", name, vDim, hDim, len(firstValues), err)
	}
	return nil
}

// rulePainter paints the row of first member rules of a value of the left
// stage, a cell for each value of the right one.
type rulePainter struct {
	VDim uint32
	HDim uint32
	// Covering lists the member pairs covering each left value.
	Covering lists
	// Pairs holds the groups of every member pair, and Columns the right
	// values of its right group.
	Pairs   []groupPair
	Columns [][]uint32
	// FirstRules holds the first rule of every member pair.
	FirstRules []uint32
	// Cutoff holds the first competing rule per row, if any.
	Cutoff []uint32
	// PaintedIn stamps every right group with the paint that painted it
	// last.
	PaintedIn []uint32
	// Stamp numbers the last paint.
	Stamp uint32
}

// ruleRow is a row of cells a painter writes, with the columns of the
// cells it wrote.
type ruleRow struct {
	Cells   []uint32
	Touched []uint32
}

// newRuleRow returns a row of hDim invalid rules.
func newRuleRow(hDim uint32) *ruleRow {
	return &ruleRow{Cells: slices.Repeat([]uint32{InvalidRule}, int(hDim))}
}

// Clear writes the invalid rule back into the cells painted.
func (m *ruleRow) Clear() {
	for _, column := range m.Touched {
		m.Cells[column] = InvalidRule
	}
	m.Touched = m.Touched[:0]
}

// newRulePainter returns the painter of the rows of the member rules of
// the stage joined with the right one.
func (m *Stage) newRulePainter(right *Stage, members []bool) *rulePainter {
	memberGroups := make([]uint32, len(m.ruleGroups))
	for rule, group := range m.ruleGroups {
		memberGroups[rule] = InvalidGroup
		if members[rule] {
			memberGroups[rule] = group
		}
	}
	rulePairs, pairs := pairRules(memberGroups, right.ruleGroups)
	// Pairs are numbered as they first appear, so a pair's first rule is
	// the one that numbers it and ascends with the pair.
	firstRules := make([]uint32, 0, len(pairs))
	for rule, pair := range rulePairs {
		if pair != InvalidGroup && int(pair) == len(firstRules) {
			firstRules = append(firstRules, uint32(rule))
		}
	}
	leftValues := make([][]uint32, len(pairs))
	columns := make([][]uint32, len(pairs))
	for pair, groups := range pairs {
		leftValues[pair] = m.group(groups.Left)
		columns[pair] = right.group(groups.Right)
	}
	return &rulePainter{
		VDim:       m.maxValue + 1,
		HDim:       right.maxValue + 1,
		Covering:   newLists(m.maxValue+1, leftValues),
		Pairs:      pairs,
		Columns:    columns,
		FirstRules: firstRules,
		Cutoff:     m.cutoff,
		PaintedIn:  make([]uint32, right.GroupCount()),
	}
}

// Covered reports whether a member pair covers a left value.
func (m *rulePainter) Covered(value uint32) bool {
	pairs := m.Covering.Get(value)
	return len(pairs) != 0 && (m.Cutoff == nil || m.FirstRules[pairs[0]] < m.Cutoff[value])
}

// Paint writes the first rule of the pairs covering a left value into the
// cells of the row they reach, which hold the invalid rule, and returns
// the row's hash: the xor of the hashes of its painted cells, each by its
// column and its rule.
func (m *rulePainter) Paint(value uint32, row *ruleRow) uint32 {
	m.Stamp++
	if m.Stamp == 0 {
		clear(m.PaintedIn)
		m.Stamp = 1
	}
	hash := uint32(0)
	for _, pair := range m.Covering.Get(value) {
		// Pairs are ordered by first rule, so the rest lose as well.
		if m.Cutoff != nil && m.FirstRules[pair] >= m.Cutoff[value] {
			break
		}
		// The cells of a right group painted in this row already hold an
		// earlier or the same rule.
		group := m.Pairs[pair].Right
		if m.PaintedIn[group] == m.Stamp {
			continue
		}
		m.PaintedIn[group] = m.Stamp
		for _, column := range m.Columns[pair] {
			if row.Cells[column] == InvalidRule {
				row.Cells[column] = m.FirstRules[pair]
				row.Touched = append(row.Touched, column)
				hash ^= mergeHash(column, m.FirstRules[pair])
			}
		}
	}
	return hash
}

// Number numbers the distinct rows of first member rules in order of first
// appearance, and returns the first value of each and the number of the
// row of every value of the left stage.
//
// A row no member pair covers is numbered the first time it appears,
// without looking for an equal one. A row equal to a numbered one by its
// hash is told apart from it by the row of that one's first value, painted
// anew.
func (m *rulePainter) Number() ([]uint32, []uint32) {
	row, other := newRuleRow(m.HDim), newRuleRow(m.HDim)
	var firstValues []uint32
	// The index numbers the stored rows by the hashes of their cells.
	numbers := newHashIndex()
	classMap := make([]uint32, m.VDim)
	uncovered := none
	for value := range m.VDim {
		covered := m.Covered(value)
		if !covered && uncovered != none {
			classMap[value] = uncovered
			continue
		}
		hash := m.Paint(value, row)
		number := none
		if covered {
			number = numbers.Find(hash, func(number uint32) bool {
				m.Paint(firstValues[number], other)
				equal := bytes.Equal(valueBytes(other.Cells), valueBytes(row.Cells))
				other.Clear()
				return equal
			})
		}
		if number == none {
			number = numbers.Add(hash)
			firstValues = append(firstValues, value)
		}
		if !covered {
			uncovered = number
		}
		classMap[value] = number
		row.Clear()
	}
	return firstValues, classMap
}

// valueBytes returns the bytes of a list of values in place.
func valueBytes(values []uint32) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(values))), len(values)*4)
}

// commitRuleTable builds one virtual slice for the class map and a stored
// row of each first value from the build context of the table's memory
// context, copies the map in, and then paints the rows after it in place.
//
// A failure leaves the table without a slice for the caller to free.
func commitRuleTable(build sdk.BuildContext, table *layout.RuleTable, painter *rulePainter, firstValues, classMap []uint32) error {
	slice := cellSlice(&table.Cells)
	classCount := uint32(len(firstValues))
	if err := build.BuildZeroedVSlice(slice, uint64(len(classMap))+uint64(classCount)*uint64(table.HDim)); err != nil {
		return err
	}
	table.ClassCount = classCount

	cursor := newCellCursor(slice)
	for len(classMap) > 0 {
		classMap = classMap[copy(cursor.Next(len(classMap)), classMap):]
	}
	rows := sliceRows(cursor, classCount, table.HDim)
	var row ruleRow
	for number, value := range firstValues {
		row.Cells = rows[number]
		for idx := range row.Cells {
			row.Cells[idx] = InvalidRule
		}
		painter.Paint(value, &row)
		row.Touched = row.Touched[:0]
	}
	commitSliceRows(cursor, rows)
	return nil
}

// FreeRuleTable releases what a join wrote into a rule table and zeroes
// it. It is safe on a zeroed table.
func FreeRuleTable(table *layout.RuleTable) {
	freeTable(&table.MemoryContext, cellSlice(&table.Cells))
	*table = layout.RuleTable{}
}
