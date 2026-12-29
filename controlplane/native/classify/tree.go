//go:build linux && (amd64 || arm64)

package classify

import (
	"encoding/binary"
	"fmt"
	"slices"
)

// TreeNode is one local attribute or joint in a parent-first tree.
// The root has parent -1. Each node is also a possible packet kind.
//
// Each endpoint uses its original rule index. A rule can end on
// several branches. It must match every stage from the root to its
// endpoint on the chosen path.
type TreeNode struct {
	Parent int
	Stage  *Stage
	Ends   []uint32
	// Before optionally bounds this root child's candidates by the
	// first matching rule of an independent path.
	//
	// The root must fully resolve those rules. The caller merges both results.
	Before []bool
}

// Tree holds the initial decision for each kind and the shared rows
// reached by unresolved packets. It owns no references to the input stages.
type Tree struct {
	roots   []uint32
	widths  []uint32
	parents []int
	rows    []treeRow
}

type treeRow struct {
	Node  int
	Cells []uint32
}

// A terminal holds the original rule number. The all-ones miss stays
// unchanged, reserving the largest 31-bit number.
const terminalBit uint32 = 1 << 31

// Lookup asks for a local class only when that node can change the result.
// A miss returns the invalid rule sentinel without an error.
func (m *Tree) Lookup(kind int, class func(node int) uint32) (uint32, error) {
	if kind < 0 || kind >= len(m.roots) {
		return InvalidRule, fmt.Errorf("unknown packet kind %d", kind)
	}
	result := m.roots[kind]
	for result&terminalBit == 0 {
		row := m.rows[result]
		if class == nil {
			return InvalidRule, fmt.Errorf("node %d: missing class lookup", row.Node)
		}
		value := class(row.Node)
		if uint64(value) >= uint64(len(row.Cells)) {
			return InvalidRule, fmt.Errorf("node %d: unknown class %d", row.Node, value)
		}
		result = row.Cells[value]
	}
	return finalRule(result), nil
}

// TreeStats counts the stored decisions after compression for one node.
type TreeStats struct {
	Rows      int
	Cells     int
	Terminals int
}

// Stats reports one entry per input node in the original order.
func (m *Tree) Stats() []TreeStats {
	stats := make([]TreeStats, len(m.roots))
	for _, row := range m.rows {
		item := &stats[row.Node]
		item.Rows++
		item.Cells += len(row.Cells)
		for _, cell := range row.Cells {
			if cell&terminalBit != 0 {
				item.Terminals++
			}
		}
	}
	return stats
}

type treeBranch struct {
	Width      int
	Bounds     []uint32
	RuleGroups []uint32
	Groups     [][]uint32
	Children   []int
	Kinds      []int
	Ends       []bool
	Members    []bool
	States     map[string][]uint32
	Rows       map[string]uint32
}

type treeCompiler struct {
	Branches []treeBranch
	Rows     []treeRow
}

// RuleCount includes rules absent from this projection.
func (m *Stage) RuleCount() int { return len(m.ruleGroups) }

// HasCutoff reports whether a competing path bounds terminal lookups.
func (m *Stage) HasCutoff() bool { return m.cutoff != nil }

// CompileTree propagates ordered candidates down the tree, then merges
// equal decision rows on the way back up.
//
// Use the original attribute stages. A cutoff from a competing lookup is
// valid only for that particular projection, not for a shared ancestor.
func CompileTree(nodes []TreeNode) (*Tree, error) {
	if len(nodes) == 0 || nodes[0].Stage == nil {
		return nil, fmt.Errorf("missing classifier root: %w", ErrInvalidRule)
	}
	count := nodes[0].Stage.RuleCount()
	if uint64(count) >= uint64(terminalBit) {
		return nil, fmt.Errorf("too many rules: %w", ErrInvalidRule)
	}
	compiler := treeCompiler{Branches: make([]treeBranch, len(nodes))}
	for idx, node := range nodes {
		if (idx == 0 && node.Parent != -1) || (idx > 0 && (node.Parent < 0 || node.Parent >= idx)) {
			return nil, fmt.Errorf("node %d: invalid parent %d: %w", idx, node.Parent, ErrInvalidRule)
		}
		if node.Stage == nil || node.Stage.HasCutoff() || node.Stage.MaxValue() == InvalidGroup {
			return nil, fmt.Errorf("node %d: incompatible stage: %w", idx, ErrInvalidRule)
		}
		branch := &compiler.Branches[idx]
		if node.Before != nil {
			if node.Parent != 0 {
				return nil, fmt.Errorf("node %d: bounds require a direct child: %w", idx, ErrInvalidRule)
			}
			m := nodes[0].Stage
			bounds, err := m.ruleMap(node.Before)
			if err != nil {
				return nil, err
			}
			branch.Bounds = bounds
		}
		branch.Width = int(node.Stage.MaxValue()) + 1
		branch.RuleGroups = node.Stage.RuleGroups()
		if len(branch.RuleGroups) != count {
			return nil, fmt.Errorf("node %d: got %d rules, want %d: %w", idx, len(branch.RuleGroups), count, ErrInvalidRule)
		}
		branch.Groups = make([][]uint32, node.Stage.GroupCount())
		for group := range branch.Groups {
			branch.Groups[group] = node.Stage.Group(uint32(group))
		}
		branch.Ends = make([]bool, count)
		branch.Members = make([]bool, count)
		branch.Rows = map[string]uint32{}
		branch.States = map[string][]uint32{}
		branch.Kinds = []int{idx}
		for _, rule := range node.Ends {
			if uint64(rule) >= uint64(count) {
				return nil, fmt.Errorf("node %d: unknown rule %d: %w", idx, rule, ErrInvalidRule)
			}
			branch.Ends[rule] = true
			branch.Members[rule] = true
		}
		if idx != 0 {
			parent := &compiler.Branches[node.Parent]
			parent.Children = append(parent.Children, idx)
		}
	}
	for idx := len(nodes) - 1; idx > 0; idx-- {
		branch := &compiler.Branches[idx]
		parent := &compiler.Branches[nodes[idx].Parent]
		parent.Kinds = append(parent.Kinds, branch.Kinds...)
		for rule, present := range branch.Members {
			parent.Members[rule] = parent.Members[rule] || present
		}
	}
	var active []uint32
	for rule, present := range compiler.Branches[0].Members {
		if present {
			active = append(active, uint32(rule))
		}
	}
	roots, err := compiler.Compile(0, InvalidRule, active)
	if err != nil {
		return nil, err
	}
	m := &Tree{
		roots:   roots,
		rows:    compiler.Rows,
		widths:  make([]uint32, len(nodes)),
		parents: make([]int, len(nodes)),
	}
	for idx, node := range nodes {
		m.widths[idx] = node.Stage.MaxValue() + 1
		m.parents[idx] = node.Parent
	}
	return m, nil
}

// treeKey preserves the full ordered sequence, including the inherited
// winner when indexing a continuation.
func treeKey(first uint32, values []uint32) string {
	data := make([]byte, 0, 4*(len(values)+1))
	data = binary.LittleEndian.AppendUint32(data, first)
	for _, value := range values {
		data = binary.LittleEndian.AppendUint32(data, value)
	}
	return string(data)
}

// Compile produces a decision for every packet kind below one incoming
// state. Sibling projections share the same local winner computation.
func (m *treeCompiler) Compile(node int, fallback uint32, active []uint32) ([]uint32, error) {
	branch := &m.Branches[node]
	key := treeKey(fallback, active)
	if cached, ok := branch.States[key]; ok {
		return cached, nil
	}
	winners := make([]uint32, branch.Width)
	for idx := range winners {
		winners[idx] = fallback
	}
	// The first endpoint of a group shadows its later endpoints on every value.
	decoded := map[uint32]bool{}
	for _, rule := range active {
		group := branch.RuleGroups[rule]
		if !branch.Ends[rule] || group == InvalidGroup || decoded[group] {
			continue
		}
		decoded[group] = true
		for _, value := range branch.Groups[group] {
			winners[value] = min(winners[value], rule)
		}
	}
	results := make([]uint32, len(m.Branches))
	for _, child := range branch.Children {
		next := &m.Branches[child]
		rows, err := m.project(node, child, active, winners)
		if err != nil {
			return nil, err
		}
		for _, kind := range next.Kinds {
			result, err := m.intern(node, rows[kind])
			if err != nil {
				return nil, err
			}
			results[kind] = result
		}
	}
	for idx := range winners {
		winners[idx] |= terminalBit
	}
	result, err := m.intern(node, winners)
	if err != nil {
		return nil, err
	}
	results[node] = result
	branch.States[key] = results
	return results, nil
}

// project groups the remaining rules by their local predicate before
// expanding them. A wildcard shared by many rules reaches each value once.
func (m *treeCompiler) project(node, child int, active, winners []uint32) ([][]uint32, error) {
	parent, next := &m.Branches[node], &m.Branches[child]
	limits := winners
	if next.Bounds != nil {
		limits = slices.Clone(winners)
		for idx, bound := range next.Bounds {
			limits[idx] = min(limits[idx], bound)
		}
	}
	groups := map[uint32][]uint32{}
	matches := make([][]uint32, len(winners))
	for _, rule := range active {
		group := parent.RuleGroups[rule]
		if !next.Members[rule] || group == InvalidGroup || next.RuleGroups[rule] == InvalidGroup {
			continue
		}
		if len(groups[group]) == 0 {
			for _, value := range parent.Groups[group] {
				if rule < limits[value] {
					matches[value] = append(matches[value], group)
				}
			}
		}
		groups[group] = append(groups[group], rule)
	}
	rows := make([][]uint32, len(m.Branches))
	for _, kind := range next.Kinds {
		rows[kind] = make([]uint32, len(winners))
	}
	// Keep this cache local to the incoming state. The same predicate
	// groups can contain different rules under another ancestor.
	type projectionKey struct {
		Limit  uint32
		Groups string
	}
	resolved := map[projectionKey][]uint32{}
	var candidates []uint32
	for value, matched := range matches {
		winner := winners[value]
		if len(matched) == 0 {
			for _, kind := range next.Kinds {
				rows[kind][value] = terminalBit | winner
			}
			continue
		}
		key := projectionKey{Limit: limits[value], Groups: treeKey(winner, matched)}
		suffix, ok := resolved[key]
		if !ok {
			candidates = candidates[:0]
			for _, group := range matched {
				for _, rule := range groups[group] {
					if rule >= limits[value] {
						break
					}
					candidates = append(candidates, rule)
				}
			}
			// Each group is ordered, but their rules can interleave.
			if len(matched) > 1 {
				slices.Sort(candidates)
			}
			var err error
			suffix, err = m.Compile(child, winner, candidates)
			if err != nil {
				return nil, err
			}
			resolved[key] = suffix
		}
		for _, kind := range next.Kinds {
			rows[kind][value] = suffix[kind]
		}
	}
	return rows, nil
}

// intern bypasses a uniform row even when the common result points to
// another lookup. Nonuniform rows can share storage only at the same node.
func (m *treeCompiler) intern(node int, cells []uint32) (uint32, error) {
	if slices.IndexFunc(cells, func(value uint32) bool { return value != cells[0] }) < 0 {
		return cells[0], nil
	}
	rows := m.Branches[node].Rows
	key := treeKey(cells[0], cells[1:])
	if existing, ok := rows[key]; ok {
		return existing, nil
	}
	if uint64(len(m.Rows)) >= uint64(terminalBit) {
		return 0, fmt.Errorf("too many continuation rows: %w", ErrInvalidRule)
	}
	index := uint32(len(m.Rows))
	m.Rows = append(m.Rows, treeRow{Node: node, Cells: cells})
	rows[key] = index
	return index, nil
}
