//go:build linux && (amd64 || arm64)

package lpm

import (
	"cmp"
	"fmt"
	"math/bits"
	"slices"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// ClassSet selects all classes or an explicit list. The zero value
// selects none.
type ClassSet struct {
	All     bool
	Classes []uint32
}

// Dimension describes the classes selected by each rule for one field.
type Dimension struct {
	Count   uint32
	Matches []ClassSet
}

// ClassTree maps a tuple of class numbers to the lowest matching value.
//
// Each class is shifted into a 64-bit key. Lookup reads the significant
// bytes of that key in network order, starting at page zero.
type ClassTree struct {
	Shifts  []uint8
	KeySize uint8
	Pages   []layout.LpmPage
}

// A field owns the scratch space for one recursion depth. Its suffix
// counts bits of later fields sharing this field's last byte.
type field struct {
	Dimension
	Index      int
	Width      int
	Suffix     int
	Subtrees   map[string][]uint32
	Common     []uint32
	CommonPeak int
	Columns    ruleColumns
	Layers     [2]layer
}

// The compiler shares suffixes across all prefixes with the same rules.
type classCompiler struct {
	Fields []field
	Values []uint32
	classPages
}

// CompileClasses builds a shared prefix tree within a byte budget.
//
// Smaller dimensions go first. For each field, all classes share the
// subtree of the wildcard rules. Each class contributes only its own
// candidates, merged with that subtree by minimum value. Several rule
// alternatives may have the same value.
//
// The compiler folds complete bytes into pages from right to left.
// An incomplete byte is passed to the preceding field. Equal pages
// share an index and a uniform answer terminates a prefix early.
// Only pages reachable from the root are published.
func CompileClasses(dimensions []Dimension, values []uint32, budget int) (*ClassTree, error) {
	pages := newClassPages(budget)
	if err := pages.Reserve(len(values) * slotBytes); err != nil {
		return nil, err
	}
	active, err := activeRules(dimensions, values)
	if err != nil {
		return nil, err
	}
	tree := &ClassTree{Shifts: make([]uint8, len(dimensions))}
	fields, err := packFields(dimensions, tree)
	if err != nil {
		return nil, err
	}
	builder := classCompiler{Fields: fields, Values: values, classPages: pages}
	tree.Pages, err = builder.Compile(active)
	if err != nil {
		return nil, err
	}
	return tree, nil
}

// Compile reduces the active rules and keeps only reachable pages.
func (m *classCompiler) Compile(active []uint32) ([]layout.LpmPage, error) {
	root, err := m.subtree(0, active)
	if err != nil {
		return nil, err
	}
	return m.compact(root)
}

// activeRules validates all entries and omits rules with empty coverage.
func activeRules(dimensions []Dimension, values []uint32) ([]uint32, error) {
	for idx, dimension := range dimensions {
		if dimension.Count == 0 {
			return nil, fmt.Errorf("dimension %d has no classes", idx)
		}
		if len(dimension.Matches) != len(values) {
			return nil, fmt.Errorf("dimension %d has %d rules, want %d", idx, len(dimension.Matches), len(values))
		}
	}
	active := make([]uint32, 0, len(values))
	for idx, value := range values {
		if value >= InvalidValue {
			return nil, fmt.Errorf("invalid class tree value %d", value)
		}
		covered := true
		for axis, dimension := range dimensions {
			set := dimension.Matches[idx]
			if set.All && len(set.Classes) != 0 {
				return nil, fmt.Errorf("dimension %d rule %d mixes all classes with a list", axis, idx)
			}
			if !set.All && len(set.Classes) == 0 {
				covered = false
			}
			for _, class := range set.Classes {
				if class >= dimension.Count {
					return nil, fmt.Errorf("class %d outside dimension %d", class, axis)
				}
			}
		}
		if covered {
			active = append(active, uint32(idx))
		}
	}
	return active, nil
}

// packFields assigns just enough bits for each field's largest class.
func packFields(dimensions []Dimension, tree *ClassTree) ([]field, error) {
	var fields []field
	width := 0
	for idx, dimension := range dimensions {
		if dimension.Count == 1 {
			continue
		}
		size := bits.Len32(dimension.Count - 1)
		width += size
		if width > 64 {
			return nil, fmt.Errorf("class key needs %d bits, maximum is 64", width)
		}
		fields = append(fields, field{
			Dimension: dimension, Index: idx, Width: size,
			Subtrees: map[string][]uint32{},
		})
	}
	slices.SortStableFunc(fields, func(left, right field) int {
		return cmp.Compare(left.Count, right.Count)
	})
	tree.KeySize = uint8(max(1, (width+7)/8))
	for idx := range fields {
		current := &fields[idx]
		width -= current.Width
		current.Suffix = width % 8
		tree.Shifts[current.Index] = uint8(width)
	}
	return fields, nil
}

// wordBytes borrows words for a lookup. Inserting a candidate list as
// a string copies its bytes so the next class can reuse the list.
func wordBytes(values []uint32) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(values))), len(values)*slotBytes)
}

// subtree returns the leading partial byte of a suffix. At a byte
// boundary the result is a single leaf or page link.
func (m *classCompiler) subtree(depth int, active []uint32) ([]uint32, error) {
	if depth == len(m.Fields) {
		winner := InvalidValue
		for _, idx := range active {
			winner = min(winner, m.Values[idx])
		}
		return []uint32{winner<<1 | valueFlag}, nil
	}

	current := &m.Fields[depth]
	key := wordBytes(active)
	if result, ok := current.Subtrees[string(key)]; ok {
		return result, nil
	}
	if err := m.Reserve(len(key)); err != nil {
		return nil, err
	}
	result, err := m.partition(depth, active)
	if err != nil {
		return nil, err
	}
	if err := m.Reserve(len(result) * slotBytes); err != nil {
		return nil, err
	}
	current.Subtrees[string(key)] = result
	return result, nil
}

// partition builds the wildcard suffix once, then applies each class's
// exceptions to a copy of the corresponding block.
func (m *classCompiler) partition(depth int, active []uint32) ([]uint32, error) {
	current := &m.Fields[depth]
	current.Common = current.Common[:0]
	for _, idx := range active {
		if current.Matches[idx].All {
			if err := m.ReserveGrowth(&current.CommonPeak, (len(current.Common)+1)*slotBytes); err != nil {
				return nil, err
			}
			current.Common = append(current.Common, idx)
		}
	}
	base, err := m.subtree(depth+1, current.Common)
	if err != nil {
		return nil, err
	}
	output := &current.Layers[0]
	output.Init(base)
	if depth+1 == len(m.Fields) {
		for _, idx := range active {
			winner := m.Values[idx]<<1 | valueFlag
			if winner >= base[0] {
				continue
			}
			for _, class := range current.Matches[idx].Classes {
				slot, err := m.block(output, class, 1)
				if err != nil {
					return nil, err
				}
				slot[0] = min(slot[0], winner)
			}
		}
	} else if err := m.mergeColumns(depth, active, base); err != nil {
		return nil, err
	}
	return m.fold(output, &current.Layers[1], current.Width+current.Suffix)
}

// Each column holds one class's candidates. Only touched classes need
// space, even for a sparse 32-bit dimension.
type ruleColumns struct {
	Size      int
	Classes   []uint32
	ClassPeak int
	Starts    map[uint32]int
	Items     []uint32
}

// Fill counts the lists before expanding any of them. Filling backwards
// preserves rule order and leaves the start of each list in the index.
func (m *ruleColumns) Fill(matches []ClassSet, active []uint32, budget *classPages) error {
	total := 0
	for _, idx := range active {
		total += len(matches[idx].Classes)
	}
	m.Size = total
	if total > len(m.Items) {
		if err := budget.Reserve((total - len(m.Items)) * slotBytes); err != nil {
			return err
		}
		m.Items = slices.Grow(m.Items, total-len(m.Items))[:total]
	}
	if m.Starts == nil {
		m.Starts = map[uint32]int{}
	}
	clear(m.Starts)
	m.Classes = m.Classes[:0]
	for _, idx := range active {
		for _, class := range matches[idx].Classes {
			if m.Starts[class] == 0 {
				if err := budget.ReserveGrowth(&m.ClassPeak, (len(m.Classes)+1)*(slotBytes+indexBytes)); err != nil {
					return err
				}
				m.Classes = append(m.Classes, class)
			}
			m.Starts[class]++
		}
	}
	slices.Sort(m.Classes)
	end := 0
	for _, class := range m.Classes {
		end += m.Starts[class]
		m.Starts[class] = end
	}
	for _, rule := range slices.Backward(active) {
		for _, class := range matches[rule].Classes {
			m.Starts[class]--
			m.Items[m.Starts[class]] = rule
		}
	}
	return nil
}

// mergeColumns visits classes in a stable order so sibling subtrees
// always consume the same budget.
func (m *classCompiler) mergeColumns(depth int, active, base []uint32) error {
	current := &m.Fields[depth]
	columns := &current.Columns
	if err := columns.Fill(current.Matches, active, &m.classPages); err != nil {
		return err
	}
	for idx, class := range columns.Classes {
		end := columns.Size
		if idx+1 < len(columns.Classes) {
			end = columns.Starts[columns.Classes[idx+1]]
		}
		extra, err := m.subtree(depth+1, columns.Items[columns.Starts[class]:end])
		if err != nil {
			return err
		}
		block, err := m.block(&current.Layers[0], class, len(base))
		if err != nil {
			return err
		}
		if len(current.Common) == 0 {
			copy(block, extra)
			continue
		}
		for idx := range block {
			block[idx], err = m.merge(base[idx], extra[idx])
			if err != nil {
				return err
			}
		}
	}
	return nil
}
