//go:build linux && (amd64 || arm64)

package classify

import (
	"cmp"
	"slices"
)

// treeNet links a network to the enclosing low prefix with the same
// high span. Enclosing prefixes precede their children.
type treeNet struct {
	Hi, Lo        intervalSpan
	Net, LoParent uint32
}

// net6Class extends a parent set by one network and its enclosing low
// prefixes. Only sets reached by an address receive a region number.
type net6Class struct {
	Parent, Net, Region uint32
	Child               uint32
}

// net6Sweep keeps the geometry and the numbering from the first pass.
// Each pass borrows the same stack and column buffer.
type net6Sweep struct {
	net6Walk
	Nets                  []treeNet
	High, Low             []uint32
	Vector                []uint32
	Levels                []sweepLevel
	Classes               classList[net6Class]
	RegionCount, RowCount uint32
}

type sweepLevel struct {
	First, End, FirstClass uint32
}

// net6Walk tracks the nested high prefixes in one pass. The first
// partial low prefix turns the uniform class into a vector of columns.
type net6Walk struct {
	Uniform, VectorLevel, Moved uint32
	NextClass                   uint32
}

func newNet6Sweep(hi, lo intervals[uint64]) *net6Sweep {
	m := &net6Sweep{
		Nets:        make([]treeNet, len(hi.Spans)),
		High:        hi.Classes,
		Low:         lo.Classes,
		Vector:      make([]uint32, lo.ClassCount),
		RegionCount: 1,
	}
	m.Classes.Add(net6Class{Parent: none, Net: none})
	for idx := range m.Nets {
		m.Nets[idx] = treeNet{Hi: hi.Spans[idx], Lo: lo.Spans[idx], Net: uint32(idx)}
	}
	slices.SortFunc(m.Nets, func(left, right treeNet) int {
		return cmp.Or(
			cmp.Compare(left.Hi.First, right.Hi.First),
			cmp.Compare(right.Hi.End, left.Hi.End),
			cmp.Compare(left.Lo.First, right.Lo.First),
			cmp.Compare(right.Lo.End, left.Lo.End),
		)
	})
	for idx := range m.Nets {
		parent := none
		if idx > 0 && m.Nets[idx-1].Hi == m.Nets[idx].Hi {
			parent = uint32(idx - 1)
		}
		for parent != none && m.Nets[parent].Lo.End <= m.Nets[idx].Lo.First {
			parent = m.Nets[parent].LoParent
		}
		m.Nets[idx].LoParent = parent
	}
	return m
}

// newClass visits parent/network pairs in the same order on every
// pass. Only the child cache belongs to the current walk.
func (m *net6Sweep) newClass(parent, net uint32) (uint32, error) {
	number := m.NextClass
	if number == m.Classes.Count {
		if number == Net6RowMark {
			return none, errNet6Classes
		}
		m.Classes.Add(net6Class{Parent: parent, Net: net, Region: none})
	} else {
		m.Classes.Get(number).Child = 0
	}
	m.NextClass++
	return number, nil
}

// move visits the gaps between nested low prefixes. A column repeated
// on both sides of a gap moves just once at this level.
func (m *net6Sweep) move(net, from, to, firstClass uint32) error {
	for _, column := range m.Low[from:to] {
		class := &m.Vector[column]
		if *class >= firstClass {
			continue
		}
		parent := m.Classes.Get(*class)
		if m.Classes.Get(parent.Child).Net != net {
			created, err := m.newClass(*class, net)
			if err != nil {
				return err
			}
			parent.Child = created
		}
		*class = parent.Child
	}
	return nil
}

// fillNet6 doubles the initialized prefix of a nonempty row with each
// copy. The last copy stops at the end of the row.
func fillNet6(cells []uint32, value uint32) {
	cells[0] = value
	for filled := 1; filled < len(cells); filled *= 2 {
		copy(cells[filled:], cells[:filled])
	}
}

// push moves every covered column into its innermost matching prefix.
func (m *net6Sweep) push(first uint32) error {
	level := sweepLevel{First: first, End: first + 1, FirstClass: m.NextClass}
	for level.End < uint32(len(m.Nets)) && m.Nets[level.End].Hi == m.Nets[first].Hi {
		level.End++
	}
	depth := uint32(len(m.Levels))
	m.Levels = append(m.Levels, level)
	if m.VectorLevel == none {
		// At most one distinct network can cover the entire low half.
		low := m.Nets[first].Lo
		if level.End == first+1 && low.First == 0 && low.End == uint32(len(m.Low)) {
			uniform, err := m.newClass(m.Uniform, first)
			m.Uniform = uniform
			return err
		}
		fillNet6(m.Vector, m.Uniform)
		m.VectorLevel = depth
		m.Moved = 0
	}

	for net := first; net < level.End; net++ {
		span := m.Nets[net].Lo
		if m.Nets[net].LoParent == none {
			m.Moved += span.End - span.First
		}
		from := span.First
		for child := net + 1; from < span.End; child++ {
			// The network end closes the gap after the last child.
			to, next := span.End, span.End
			if child < level.End && m.Nets[child].Lo.First < span.End {
				if m.Nets[child].LoParent != net {
					continue
				}
				to, next = m.Nets[child].Lo.First, m.Nets[child].Lo.End
			}
			if err := m.move(net, from, to, level.FirstClass); err != nil {
				return err
			}
			from = next
		}
	}
	return nil
}

// pop restores the parent class of each column moved by this level.
func (m *net6Sweep) pop() {
	depth := uint32(len(m.Levels) - 1)
	level := m.Levels[depth]
	m.Levels = m.Levels[:depth]
	if m.VectorLevel == none {
		m.Uniform = m.Classes.Get(m.Uniform).Parent
		return
	}
	if m.VectorLevel == depth {
		m.VectorLevel = none
		return
	}
	for net := level.First; net < level.End; net++ {
		if m.Nets[net].LoParent != none {
			continue
		}
		span := m.Nets[net].Lo
		m.Moved -= span.End - span.First
		for idx := span.First; idx < span.End; idx++ {
			class := &m.Vector[m.Low[idx]]
			if *class >= level.FirstClass {
				*class = m.Classes.Get(*class).Parent
			}
		}
	}
}

func (m *net6Sweep) region(class uint32) uint32 {
	region := &m.Classes.Get(class).Region
	if *region == none {
		*region = m.RegionCount
		m.RegionCount++
	}
	return *region
}

// walk visits each high class once, with its covering prefixes active.
func (m *net6Sweep) walk(visit func(high uint32) error) error {
	m.net6Walk = net6Walk{VectorLevel: none, NextClass: 1}
	m.Levels = m.Levels[:0]
	m.Classes.Get(0).Child = 0
	var next, seen uint32
	for interval, class := range m.High {
		for len(m.Levels) != 0 {
			top := m.Levels[len(m.Levels)-1]
			if m.Nets[top.First].Hi.End > uint32(interval) {
				break
			}
			m.pop()
		}
		for next < uint32(len(m.Nets)) && m.Nets[next].Hi.First == uint32(interval) {
			if err := m.push(next); err != nil {
				return err
			}
			next = m.Levels[len(m.Levels)-1].End
		}
		// High classes are numbered on first appearance. A gap after a
		// nested prefix repeats the same row.
		if class < seen {
			continue
		}
		seen++
		if err := visit(class); err != nil {
			return err
		}
	}
	return nil
}

// sparse reports whether the uncovered columns dominate the row.
// The number of covered intervals bounds the number of exceptions.
func (m *net6Sweep) sparse() bool {
	return uint64(m.Moved)*8 < uint64(len(m.Vector))
}

// exceptions visits the columns covered by any active low prefix.
// Overlapping prefixes can repeat a column with the same final class.
func (m *net6Sweep) exceptions(yield func(uint32) bool) {
	for _, level := range slices.Backward(m.Levels[m.VectorLevel:]) {
		for _, net := range m.Nets[level.First:level.End] {
			if net.LoParent != none {
				continue
			}
			for _, column := range m.Low[net.Lo.First:net.Lo.End] {
				if !yield(column) {
					return
				}
			}
		}
	}
}

// NumberRegions numbers only reachable sets of covering networks.
//
// Each high class gets a direct region number when the low half is
// immaterial. The other entries stay unset for the split rows.
func (m *net6Sweep) NumberRegions(highRegions []uint32) error {
	return m.walk(func(high uint32) error {
		if m.VectorLevel == none {
			highRegions[high] = m.region(m.Uniform)
			return nil
		}
		if m.RowCount == Net6RowMark {
			return errNet6Classes
		}
		highRegions[high] = none
		m.RowCount++
		if m.sparse() {
			m.region(m.Uniform)
			for column := range m.exceptions {
				m.region(m.Vector[column])
			}
		} else {
			for _, class := range m.Vector {
				m.region(class)
			}
		}
		return nil
	})
}

// fillRow writes every column of a split row, either directly or by
// filling the background once and patching the covered columns.
func (m *net6Sweep) fillRow(row, values []uint32) {
	value := func(class uint32) uint32 {
		return values[m.Classes.Get(class).Region]
	}
	if m.sparse() {
		fillNet6(row, value(m.Uniform))
		for column := range m.exceptions {
			row[column] = value(m.Vector[column])
		}
		return
	}
	for column, class := range m.Vector {
		row[column] = value(class)
	}
}

// SplitRows emits one row for each high class that depends on the low
// half. The caller may modify the row until the next visit.
func (m *net6Sweep) SplitRows(values []uint32, visit func(high uint32, row []uint32) error) error {
	row := make([]uint32, len(m.Vector))
	return m.walk(func(high uint32) error {
		if m.VectorLevel == none {
			return nil
		}
		m.fillRow(row, values)
		return visit(high, row)
	})
}

// NetRegions lists each network's regions in class creation order.
func (m *net6Sweep) NetRegions() lists {
	count := len(m.Nets)
	visit := func(each func(net, region uint32)) {
		for first := uint32(1); first < m.Classes.Count; first++ {
			region := m.Classes.Get(first).Region
			if region == none {
				continue
			}
			for class := first; class != 0; class = m.Classes.Get(class).Parent {
				for net := m.Classes.Get(class).Net; net != none; net = m.Nets[net].LoParent {
					each(m.Nets[net].Net, region)
				}
			}
		}
	}
	regions := lists{Offsets: make([]int, count+1)}
	visit(func(net, _ uint32) {
		regions.Offsets[net+1]++
	})
	for net := range count {
		regions.Offsets[net+1] += regions.Offsets[net]
	}
	regions.Items = make([]uint32, regions.Offsets[count])
	filled := slices.Clone(regions.Offsets[:count])
	visit(func(net, region uint32) {
		regions.Items[filled[net]] = region
		filled[net]++
	})
	return regions
}
