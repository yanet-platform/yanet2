//go:build linux && (amd64 || arm64)

package classify

import (
	"cmp"
	"slices"
)

// treeNet is a masked network as the sweep reads it: the high and the
// low intervals it covers, the network it is, and the nearest network of
// its high interval enclosing its low one.
type treeNet struct {
	Hi       intervalSpan
	Lo       intervalSpan
	Net      uint32
	LoParent uint32
}

// sweepLevel is an entered high interval: its networks and the first
// class it made.
type sweepLevel struct {
	First      uint32
	End        uint32
	FirstClass uint32
}

// net6Class is a set of networks covering a cell: the networks of its
// parent class plus a tree network and the networks of its high interval
// enclosing it. Region is numbered when the sweep first writes the
// class; Child is the class the parent moved into under the network
// applied last.
type net6Class struct {
	Parent uint32
	Net    uint32
	Region uint32
	Child  uint32
}

// net6Sweep walks the high intervals of the networks, nested ones
// inside, keeping the class of every low class.
//
// Class 0 is the empty set. While no entered network has a partial low
// half every low class shares the uniform class; otherwise the vector
// holds the class of every low class, and only the ones under the levels
// entered since it was filled may hold another class than the uniform.
type net6Sweep struct {
	// Nets holds the masked networks, the enclosing intervals first.
	Nets      []treeNet
	LoClasses []uint32
	LoCount   uint32
	// Columns is the count of low classes, the width of a table row.
	Columns uint32
	// Levels holds the entered high intervals, the innermost last.
	Levels      []sweepLevel
	Uniform     uint32
	VectorLevel uint32
	Vector      []uint32
	// Moved counts the low intervals under the levels from the vector
	// one.
	Moved       uint32
	Classes     classList[net6Class]
	RegionCount uint32
	RowCount    uint32
}

func newNet6Sweep(nets []network6, hiSpans, loSpans []intervalSpan, lo *intervals[uint64]) *net6Sweep {
	m := &net6Sweep{
		Nets:      make([]treeNet, 0, len(nets)),
		LoClasses: lo.Classes,
		LoCount:   uint32(len(lo.Starts)),
		Columns:   lo.ClassCount,
		Vector:    make([]uint32, lo.ClassCount),
	}
	for idx, net := range nets {
		if !net.IsAny() {
			m.Nets = append(m.Nets, treeNet{Hi: hiSpans[idx], Lo: loSpans[idx], Net: uint32(idx)})
		}
	}
	// Enclosing intervals precede the ones they enclose: first ascending,
	// end descending, the high half first.
	slices.SortFunc(m.Nets, func(left, right treeNet) int {
		return cmp.Or(
			cmp.Compare(left.Hi.First, right.Hi.First),
			cmp.Compare(right.Hi.End, left.Hi.End),
			cmp.Compare(left.Lo.First, right.Lo.First),
			cmp.Compare(right.Lo.End, left.Lo.End),
		)
	})
	// The nearest low interval enclosing a network of a high interval is
	// the previous network or one of the networks enclosing it.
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

// partial reports whether a network leaves part of the low half out.
func (m *net6Sweep) partial(net *treeNet) bool {
	return net.Lo.First != 0 || net.Lo.End != m.LoCount
}

// newClass adds the class of a parent class plus a network; the classes
// stay below the row mark.
func (m *net6Sweep) newClass(parent, net uint32) (uint32, error) {
	if m.Classes.Count == Net6RowMark {
		return none, errNet6Classes
	}
	return m.Classes.Add(net6Class{Parent: parent, Net: net, Region: none}), nil
}

// move moves the low classes of the low intervals from up to to into
// the classes of a network of the level entered last. A low class
// repeats only in the gaps around a nested low interval, where the
// innermost network is the same, so one the level already moved keeps
// its class.
func (m *net6Sweep) move(net, from, to, firstClass uint32) error {
	for idx := from; idx < to; idx++ {
		class := &m.Vector[m.LoClasses[idx]]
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

// Push enters the high interval of the networks from first: every low
// class under them moves into a class of its own for the level, the
// class of the innermost network over it. The networks nested in one
// follow it, so a network moves the gaps between the networks directly
// nested in it.
func (m *net6Sweep) Push(first uint32) error {
	level := sweepLevel{First: first, End: first, FirstClass: m.Classes.Count}
	partial := false
	for level.End < uint32(len(m.Nets)) && m.Nets[level.End].Hi == m.Nets[first].Hi {
		if m.partial(&m.Nets[level.End]) {
			partial = true
		}
		level.End++
	}
	depth := uint32(len(m.Levels))
	m.Levels = append(m.Levels, level)
	if m.VectorLevel == none && partial {
		for column := range m.Vector {
			m.Vector[column] = m.Uniform
		}
		m.VectorLevel = depth
		m.Moved = 0
	}
	if m.VectorLevel == none {
		// The only network of the level covers the whole low half.
		uniform, err := m.newClass(m.Uniform, first)
		m.Uniform = uniform
		return err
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

// Pop leaves the innermost level: every low class it moved returns to
// the parent of its class.
func (m *net6Sweep) Pop() {
	depth := uint32(len(m.Levels) - 1)
	level := m.Levels[depth]
	m.Levels = m.Levels[:depth]
	if m.VectorLevel == none {
		m.Uniform = m.Classes.Get(m.Uniform).Parent
		return
	}
	if m.VectorLevel == depth {
		// The vector dies with the level that filled it.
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
			class := &m.Vector[m.LoClasses[idx]]
			if *class >= level.FirstClass {
				*class = m.Classes.Get(*class).Parent
			}
		}
	}
}

// region numbers a class the first time the sweep writes it.
func (m *net6Sweep) region(class uint32) uint32 {
	region := &m.Classes.Get(class).Region
	if *region == none {
		*region = m.RegionCount
		m.RegionCount++
	}
	return *region
}

// writeRow numbers the regions of a split row in traversal order. On the
// first pass the caller needs only their numbers and supplies no cells.
func (m *net6Sweep) writeRow(cells, values []uint32) {
	if uint64(m.Moved)*8 >= uint64(m.Columns) {
		for column, class := range m.Vector {
			region := m.region(class)
			if cells != nil {
				cells[column] = values[region]
			}
		}
		return
	}
	uniform := m.region(m.Uniform)
	for column := range cells {
		cells[column] = values[uniform]
	}
	for depth := uint32(len(m.Levels)); depth > m.VectorLevel; {
		depth--
		level := m.Levels[depth]
		for net := level.First; net < level.End; net++ {
			if m.Nets[net].LoParent != none {
				continue
			}
			span := m.Nets[net].Lo
			for idx := span.First; idx < span.End; idx++ {
				column := m.LoClasses[idx]
				region := m.region(m.Vector[column])
				if cells != nil {
					cells[column] = values[region]
				}
			}
		}
	}
}

// SweepRows numbers regions and split rows in interval order on every pass.
//
// A high class repeats only in gaps around nested networks. The same
// networks cover it each time, so its first visit fixes the entire row.
func (m *net6Sweep) SweepRows(rows, hiClasses, values []uint32, write func([]uint32) error) error {
	clear(rows)
	m.Levels = m.Levels[:0]
	m.Uniform = 0
	m.VectorLevel = none
	m.Classes.Count = 0
	m.Classes.Add(net6Class{Parent: none, Net: none})
	m.RegionCount = 1
	m.RowCount = 0
	var cells []uint32
	if write != nil {
		cells = make([]uint32, m.Columns)
	}
	next := uint32(0)
	for interval, class := range hiClasses {
		for len(m.Levels) != 0 && m.Nets[m.Levels[len(m.Levels)-1].First].Hi.End <= uint32(interval) {
			m.Pop()
		}
		for next < uint32(len(m.Nets)) && m.Nets[next].Hi.First == uint32(interval) {
			if err := m.Push(next); err != nil {
				return err
			}
			next = m.Levels[len(m.Levels)-1].End
		}
		if m.VectorLevel == none {
			rows[class] = m.region(m.Uniform)
			continue
		}
		if rows[class]&Net6RowMark != 0 {
			continue
		}
		if m.RowCount == Net6RowMark {
			return errNet6Classes
		}
		rows[class] = Net6RowMark | m.RowCount
		m.RowCount++
		m.writeRow(cells, values)
		if write != nil {
			if err := write(cells); err != nil {
				return err
			}
		}
	}
	return nil
}

// NetRegions lists the regions of the classes holding each of count
// networks, in the order of the classes. A network without a mask lists
// none.
func (m *net6Sweep) NetRegions(count int) lists {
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
