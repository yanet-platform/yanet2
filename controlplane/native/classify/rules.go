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
// named name, its map a child of that titled classes, and its stored rows
// one virtual slice of the entity, which owns the table. An entity
// without an agent, as in tests, keeps the rows in one block. A failure
// frees the table and leaves it zeroed.
//
// The count of the distinct rows is known only once every row is joined,
// so the join takes two passes. The first numbers the rows and keeps the
// first value of each stored one. The second builds the slice of the
// stored rows and paints each row of a first value in place, as Join
// writes a value table, and the class map follows.
func (m *Stage) JoinRules(right *Stage, members []bool, table *layout.RuleTable, entity *layout.CpEntity, name string) error {
	if len(right.ruleGroups) != len(m.ruleGroups) || len(members) != len(m.ruleGroups) {
		return fmt.Errorf(
			"the stages group %d and %d rules of %d members: %w",
			len(m.ruleGroups), len(right.ruleGroups), len(members), ErrInvalidRule,
		)
	}
	*table = layout.RuleTable{}
	vDim, hDim := m.maxValue+1, right.maxValue+1
	parent := &entity.MemoryContext
	tableContext := shmalloc.AllocNode[layout.MemoryContext](parent, 0)
	if tableContext == nil {
		return fmt.Errorf("rule table %q of %d by %d: memory context: %w", name, vDim, hDim, shmalloc.ErrNoMemory)
	}
	shmalloc.ContextInitFrom(tableContext, parent, name)
	table.MemoryContext.Set(tableContext)
	table.VDim = vDim
	table.HDim = hDim

	painter := m.newRulePainter(right, members)
	firstValues, classMap := painter.Number()
	if err := commitRuleTable(table, entity, painter, firstValues, classMap); err != nil {
		FreeRuleTable(table, entity)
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
		PaintedIn:  make([]uint32, right.GroupCount()),
	}
}

// Covered reports whether a member pair covers a left value.
func (m *rulePainter) Covered(value uint32) bool {
	return len(m.Covering.Get(value)) != 0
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

// commitRuleTable builds one virtual slice of the entity in the table's
// memory context for a stored row of each first value, paints the rows in
// place, and then writes the class map.
//
// A failure leaves what it wrote for the caller to free.
func commitRuleTable(table *layout.RuleTable, entity *layout.CpEntity, painter *rulePainter, firstValues, classMap []uint32) error {
	tableContext := table.MemoryContext.Get()
	slice := cellSlice(&table.Rows)
	classCount := uint32(len(firstValues))
	if err := sdk.BuildZeroedVSlice(tableContext, entity, slice, uint64(classCount)*uint64(table.HDim)); err != nil {
		return err
	}
	table.ClassCount = classCount
	rows := sliceRows(slice, classCount, table.HDim)
	var row ruleRow
	for number, value := range firstValues {
		row.Cells = rows[number]
		for idx := range row.Cells {
			row.Cells[idx] = InvalidRule
		}
		painter.Paint(value, &row)
		row.Touched = row.Touched[:0]
	}
	commitSliceRows(slice, rows)

	values, err := initVline(&table.ClassMap, tableContext, "classes", uint32(len(classMap)))
	if err != nil {
		return err
	}
	copy(values, classMap)
	return nil
}

// FreeRuleTable releases what a join wrote into a rule table and zeroes
// it. It unlinks stored rows of several extents from the entity that owns
// the table, and is safe on a zeroed table.
//
// Rows of several extents must be freed with the entity that links them,
// or the free panics with the refusal, as a misuse of the allocator does.
func FreeRuleTable(table *layout.RuleTable, entity *layout.CpEntity) {
	freeVline(&table.ClassMap)
	freeTable(&table.MemoryContext, cellSlice(&table.Rows), entity, "rule table")
	*table = layout.RuleTable{}
}
