//go:build linux && (amd64 || arm64)

package classify

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// finalRule strips the terminal bit while preserving a miss.
func finalRule(result uint32) uint32 {
	if result == InvalidRule {
		return InvalidRule
	}
	return result &^ terminalBit
}

// rootDecision also handles a root bypassed for this packet kind.
func (m *Tree) rootDecision(kind, value int) uint32 {
	root := m.roots[kind]
	if root&terminalBit == 0 && m.rows[root].Node == 0 {
		return m.rows[root].Cells[value]
	}
	return root
}

// CommitRoot writes the winners for packets whose path ends at the root.
func (m *Tree) CommitRoot(line *layout.Vline, context *layout.MemoryContext, name string) error {
	if len(m.roots) == 0 {
		return ErrInvalidRule
	}
	values, err := initVline(line, context, name, m.widths[0])
	if err != nil {
		*line = layout.Vline{}
		return err
	}
	for idx := range values {
		values[idx] = finalRule(m.rootDecision(0, idx))
	}
	return nil
}

// TreePath describes the shared tables for one packet kind.
//
// The root map selects a terminal result or a continuation row. On a
// three-stage path it can also jump straight to a leaf row.
type TreePath struct {
	Kind     int
	Root     *layout.RuleTable
	Name     string
	Leaf     *layout.ValueTable
	LeafName string
	// Bounded adds the earliest winner to the end of each two-stage
	// row so another path can settle the packet before the lookup.
	Bounded bool
}

// CommitPaths writes a set of paths into distinct, empty destinations.
// A failure releases every allocation made by this call.
//
// After publication the owner releases each root as a rule table and
// each leaf as a value table.
func (m *Tree) CommitPaths(entity *layout.CpEntity, paths ...TreePath) error {
	// A bypassed leaf may stay empty. Its memory context alone cannot
	// detect that another path was given the same destination.
	leaves := map[*layout.ValueTable]bool{}
	for _, path := range paths {
		if path.Leaf != nil {
			if leaves[path.Leaf] {
				return fmt.Errorf("tree path %q: shared leaf destination: %w", path.Name, ErrInvalidRule)
			}
			leaves[path.Leaf] = true
		}
	}
	for idx, path := range paths {
		if err := m.commitPath(entity, path); err != nil {
			for _, previous := range paths[:idx] {
				if previous.Leaf != nil {
					FreeJoin(previous.Leaf)
				}
				FreeRuleTable(previous.Root)
			}
			return fmt.Errorf("tree path %q: %w", path.Name, err)
		}
	}
	return nil
}

// skipChildBit identifies a direct jump from the root to the leaf.
// A terminal always takes precedence, including the all-ones miss.
const skipChildBit uint32 = 1 << 30

func (m *Tree) commitPath(entity *layout.CpEntity, path TreePath) error {
	kind := path.Kind
	if kind <= 0 || kind >= len(m.roots) || path.Root == nil || !path.Root.MemoryContext.IsNil() {
		return fmt.Errorf("invalid kind or destination for node %d: %w", kind, ErrInvalidRule)
	}
	child := kind
	if path.Leaf != nil {
		child = m.parents[kind]
		if child <= 0 || path.Bounded || !path.Leaf.MemoryContext.IsNil() || len(m.rows) >= int(skipChildBit) {
			return fmt.Errorf("invalid three-stage path for node %d: %w", kind, ErrInvalidRule)
		}
	}
	if m.parents[child] != 0 {
		return fmt.Errorf("path depth does not match tables for node %d: %w", kind, ErrInvalidRule)
	}
	width := m.widths[child]
	if path.Bounded {
		if width == ^uint32(0) {
			return fmt.Errorf("no room for row bound: %w", ErrInvalidRule)
		}
		width++
	}

	var rows, leaves treeRowIDs
	decisions := make([]uint32, m.widths[0])
	for idx := range decisions {
		result := m.rootDecision(kind, idx)
		switch {
		case result&terminalBit != 0:
			decisions[idx] = result
		case m.rows[result].Node == child:
			decisions[idx] = rows.Number(result)
		default:
			decisions[idx] = skipChildBit | leaves.Number(result)
		}
	}
	cursor, err := initRuleRows(path.Root, entity, path.Name, width, uint32(len(rows.IDs)), decisions)
	if err != nil {
		return err
	}
	for _, id := range rows.IDs {
		first := InvalidRule
		cells := m.rows[id].Cells
		for len(cells) != 0 {
			run := cursor.Next(len(cells))
			if path.Leaf == nil {
				for idx := range run {
					run[idx] = finalRule(cells[idx])
					first = min(first, run[idx])
				}
			} else {
				for idx := range run {
					result := cells[idx]
					if result&terminalBit == 0 {
						result = leaves.Number(result)
					}
					run[idx] = result
				}
			}
			cells = cells[len(run):]
		}
		if path.Bounded {
			cursor.Next(1)[0] = first
		}
	}
	if len(leaves.IDs) == 0 {
		return nil
	}
	last, err := initValueTable(path.Leaf, entity, leafName(path.LeafName, "table"), uint32(len(leaves.IDs)), m.widths[kind])
	if err != nil {
		FreeRuleTable(path.Root)
		*path.Leaf = layout.ValueTable{}
		return err
	}
	for idx, id := range leaves.IDs {
		for col, result := range m.rows[id].Cells {
			last[idx][col] = finalRule(result)
		}
	}
	commitSliceRows(newCellCursor(cellSlice(&path.Leaf.Values)), last)
	return nil
}

// treeRowIDs assigns dense local numbers in order of first use.
type treeRowIDs struct {
	IDs   []uint32
	local map[uint32]uint32
}

func (m *treeRowIDs) Number(id uint32) uint32 {
	if number, ok := m.local[id]; ok {
		return number
	}
	if m.local == nil {
		m.local = map[uint32]uint32{}
	}
	number := uint32(len(m.IDs))
	m.IDs = append(m.IDs, id)
	m.local[id] = number
	return number
}
