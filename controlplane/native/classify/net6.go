//go:build linux && (amd64 || arm64)

package classify

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math/bits"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// Net6RowMark marks a high half value that selects a dense table row or
// the first directory entry of a paged row.
const Net6RowMark = 0x40000000

// errNet6Classes reports networks that cross into more classes than a
// high half value can tell from the row mark.
var errNet6Classes = fmt.Errorf("the networks make %d classes or more: %w", Net6RowMark, ErrInvalidRule)

// Net6Network is an IPv6 network as a rule spells it: an address and a
// mask, each 64-bit half of the mask a prefix of its own.
type Net6Network struct {
	Addr [16]byte
	Mask [16]byte
}

// Net6Rule is what one rule matches on an IPv6 network attribute.
type Net6Rule struct {
	// Networks lists the IPv6 networks the rule matches. An empty list
	// matches nothing. A zero mask matches every address.
	Networks []Net6Network
	// Absent marks a rule outside the projection the ruleset spells.
	Absent bool
}

// Net6 holds the stage of an IPv6 network attribute.
type Net6 struct {
	stage Stage
}

// PendingNet6 holds an IPv6 stage and the information needed to emit
// its rows after the consumer has chosen equivalent outputs.
type PendingNet6 struct {
	Net6
	attr               *layout.ClassifyAttrNet6
	entity             *layout.CpEntity
	name               string
	hi, lo             intervals[uint64]
	sweep              *net6Sweep
	rows, regionValues []uint32
}

// Stage returns the stage a join consumes, a copy, so the compile keeps
// its own.
func (m *Net6) Stage() *Stage {
	stage := m.stage
	return &stage
}

// half is one 64-bit half of a network: its first value and its prefix
// length.
type half struct {
	From uint64
	Bits uint8
}

// To returns the last value of the half.
func (m half) To() uint64 {
	return m.From | ^uint64(0)>>m.Bits
}

// network6 is an IPv6 network as the compile reads it, by its halves.
type network6 struct {
	Hi half
	Lo half
}

// foldNetwork6 folds a network into a list's hash, as the IPv6 compile's
// hash does: the bytes of the masked address, then those of the mask,
// both high half first.
func foldNetwork6(hash uint32, item network6) uint32 {
	for _, value := range [2]uint64{item.Hi.From, item.Lo.From} {
		for shift := 56; shift >= 0; shift -= 8 {
			hash = hash*31 + uint32(value>>shift&0xff)
		}
	}
	for _, bits := range [2]uint8{item.Hi.Bits, item.Lo.Bits} {
		mask := ^uint64(0) << (64 - bits)
		for shift := 56; shift >= 0; shift -= 8 {
			hash = hash*31 + uint32(mask>>shift&0xff)
		}
	}
	return hash
}

// IsAny reports whether the network has no mask at all.
func (m network6) IsAny() bool {
	return m.Hi.Bits == 0 && m.Lo.Bits == 0
}

// CompileNet6 compiles the IPv6 network attribute of a ruleset to its
// lookups and its stage.
//
// The compile zeroes the attribute first. It writes the join table and
// both interval indexes in child contexts of the entity. A failure frees
// them and leaves the attribute zeroed.
//
// Each half of the address space is cut into classes as the IPv4 one is,
// and a network covers a run of high intervals by a run of low ones. A
// region is the set of networks covering a cell of the two, found by a
// sweep over the high half and numbered in the order it writes them.
func CompileNet6(rules []Net6Rule, attr *layout.ClassifyAttrNet6, entity *layout.CpEntity, name string) (*Net6, error) {
	pending, err := PrepareNet6(rules, attr, entity, name)
	if err != nil {
		return nil, err
	}
	if err := pending.Commit(nil); err != nil {
		return nil, err
	}
	compiled := pending.Net6
	return &compiled, nil
}

// PrepareNet6 compiles the stage without allocating the lookup tables.
// Commit writes them once the final output classes are known.
func PrepareNet6(rules []Net6Rule, attr *layout.ClassifyAttrNet6, entity *layout.CpEntity, name string) (*PendingNet6, error) {
	*attr = layout.ClassifyAttrNet6{}
	nets, starts, err := normalizeNet6Rules(rules)
	if err != nil {
		return nil, err
	}
	netsOf := func(rule int) []network6 {
		return nets[starts[rule]:starts[rule+1]]
	}
	groups, firsts := groupRules(len(rules), func(idx int) ([]network6, bool) {
		return netsOf(idx), rules[idx].Absent
	}, foldNetwork6)

	// The networks of the groups, each distinct one once, and the one at
	// every place of a group's first rule.
	uniqueOf := map[network6]uint32{}
	var unique []network6
	uniqueAt := make([]uint32, len(nets))
	for _, first := range firsts {
		for place := starts[first]; place < starts[first+1]; place++ {
			number, ok := uniqueOf[nets[place]]
			if !ok {
				number = uint32(len(unique))
				uniqueOf[nets[place]] = number
				unique = append(unique, nets[place])
			}
			uniqueAt[place] = number
		}
	}

	hi, hiSpans := cutHalves(unique, func(net network6) half { return net.Hi })
	lo, loSpans := cutHalves(unique, func(net network6) half { return net.Lo })
	if lo.ClassCount > Net6RowMark {
		return nil, errNet6Classes
	}
	sweep := newNet6Sweep(unique, hiSpans, loSpans, &lo)
	rows := make([]uint32, hi.ClassCount)
	if err := sweep.SweepRows(rows, hi.Classes, nil, nil); err != nil {
		return nil, err
	}
	regions := sweep.NetRegions(len(unique))

	regionValues := make([]uint32, sweep.RegionCount)
	refiner := newRefiner(sweep.RegionCount)
	for _, first := range firsts {
		if net6RuleIsAny(netsOf(int(first))) {
			continue
		}
		refiner.NewGeneration()
		for place := starts[first]; place < starts[first+1]; place++ {
			for _, region := range regions.Get(uniqueAt[place]) {
				regionValues[region] = refiner.Touch(regionValues[region])
			}
		}
	}
	numbers, count := refiner.Numbers()
	for region := range regionValues {
		regionValues[region] = numbers[regionValues[region]]
	}

	stage := newStage(groups, len(firsts), count, func(group uint32, builder *stageBuilder) {
		first := firsts[group]
		if net6RuleIsAny(netsOf(int(first))) {
			for _, value := range regionValues {
				builder.Reach(value)
			}
			return
		}
		for place := starts[first]; place < starts[first+1]; place++ {
			for _, region := range regions.Get(uniqueAt[place]) {
				builder.Reach(regionValues[region])
			}
		}
	})

	return &PendingNet6{
		stage: stage, attr: attr, entity: entity, name: name,
		hi: hi, lo: lo, sweep: sweep, rows: rows, regionValues: regionValues,
	}, nil
}

// Commit writes the two indexes and the rows they share. A failure frees
// the entire attribute.
//
// A supplied map must cover every original class and keep the top two
// bits clear. It applies before equivalent rows and columns are merged.
func (m *PendingNet6) Commit(classes []uint32) error {
	if err := m.commit(classes); err != nil {
		FreeNet6(m.attr)
		return err
	}
	return nil
}

// writeRows replays the sweep with the final class of every region.
func (m *PendingNet6) writeRows(write func([]uint32) error) error {
	return m.sweep.SweepRows(m.rows, m.hi.Classes, m.regionValues, write)
}

func (m *PendingNet6) commit(classes []uint32) error {
	attr := m.attr
	var rows, columns []uint32
	var err error
	write := m.writeRows
	if classes != nil {
		for idx, value := range m.regionValues {
			if int(value) >= len(classes) || classes[value] >= Net6RowMark {
				return fmt.Errorf("invalid IPv6 mapping for class %d: %w", value, ErrInvalidRule)
			}
			m.regionValues[idx] = classes[value]
		}
		if m.sweep.RowCount != 0 {
			write, rows, columns, err = mergeNet6Rows(attr, write)
			if err != nil {
				return err
			}
		}
	} else if m.sweep.RowCount != 0 {
		attr.Rows, attr.Columns = m.sweep.RowCount, m.sweep.Columns
	}
	if attr.Rows > 0 {
		if err := buildNet6Table(attr, m.entity, leafName(m.name, "comb"), write); err != nil {
			return err
		}
	}
	// A constant merged row becomes a direct class. Paged rows store
	// their directory offset so a lookup only adds the page number.
	for idx, row := range m.rows {
		if row&Net6RowMark == 0 {
			m.rows[idx] = m.regionValues[row]
			continue
		}
		if rows != nil {
			row = rows[row&^Net6RowMark]
		}
		if row&Net6RowMark != 0 && attr.PageCount != 0 {
			row = Net6RowMark | (row&^Net6RowMark)*net6PageStride(attr.Columns)
		}
		m.rows[idx] = row
	}
	attr.HiShift, err = buildNet6Index(&attr.Hi, m.entity, leafName(m.name, "hi"), m.hi, m.rows)
	if err != nil {
		return err
	}
	if attr.Rows == 0 {
		m.lo.Starts, m.lo.Classes = m.lo.Starts[:1], []uint32{0}
	}
	attr.LoShift, err = buildNet6Index(&attr.Lo, m.entity, leafName(m.name, "lo"), m.lo, columns)
	return err
}

// normalizeNet6Rules returns the networks of every rule in one slice,
// rule after rule, none for an absent one, and where every rule's
// networks begin, one more entry where the last rule's end.
func normalizeNet6Rules(rules []Net6Rule) ([]network6, []int, error) {
	total := 0
	for _, rule := range rules {
		if !rule.Absent {
			total += len(rule.Networks)
		}
	}
	nets := make([]network6, 0, total)
	starts := make([]int, 0, len(rules)+1)
	for idx, rule := range rules {
		starts = append(starts, len(nets))
		if rule.Absent {
			continue
		}
		for _, network := range rule.Networks {
			hi, hiOK := newHalf(binary.BigEndian.Uint64(network.Addr[:8]), binary.BigEndian.Uint64(network.Mask[:8]))
			lo, loOK := newHalf(binary.BigEndian.Uint64(network.Addr[8:]), binary.BigEndian.Uint64(network.Mask[8:]))
			if !hiOK || !loOK {
				return nil, nil, fmt.Errorf("rule %d: mask %x has a half that is not a prefix: %w", idx, network.Mask, ErrInvalidRule)
			}
			nets = append(nets, network6{Hi: hi, Lo: lo})
		}
	}
	starts = append(starts, len(nets))
	return nets, starts, nil
}

// newHalf returns the half of an address and a mask, and whether the
// mask is a prefix.
func newHalf(address, mask uint64) (half, bool) {
	length := bits.LeadingZeros64(^mask)
	return half{From: address & mask, Bits: uint8(length)}, mask == ^uint64(0)<<(64-length)
}

// net6RuleIsAny reports whether the rule includes an unmasked network.
func net6RuleIsAny(nets []network6) bool {
	return slices.ContainsFunc(nets, network6.IsAny)
}

// cutHalves cuts one half of the address space by the halves of the
// networks and returns the intervals and the span of every network's
// half; a half without a mask spans them all.
func cutHalves(nets []network6, halfOf func(network6) half) (intervals[uint64], []intervalSpan) {
	order := make([]int, 0, len(nets))
	for idx, net := range nets {
		if halfOf(net).Bits > 0 {
			order = append(order, idx)
		}
	}
	slices.SortFunc(order, func(left, right int) int {
		leftHalf, rightHalf := halfOf(nets[left]), halfOf(nets[right])
		return cmp.Or(cmp.Compare(leftHalf.From, rightHalf.From), cmp.Compare(leftHalf.Bits, rightHalf.Bits))
	})
	var distinct []half
	distinctOf := make([]uint32, len(nets))
	for _, idx := range order {
		if count := len(distinct); count == 0 || distinct[count-1] != halfOf(nets[idx]) {
			distinct = append(distinct, halfOf(nets[idx]))
		}
		distinctOf[idx] = uint32(len(distinct) - 1)
	}
	cut := cutIntervals(len(distinct), func(idx int) (uint64, uint64) {
		return distinct[idx].From, distinct[idx].To()
	})
	spans := make([]intervalSpan, len(nets))
	for idx, net := range nets {
		spans[idx] = intervalSpan{End: uint32(len(cut.Starts))}
		if halfOf(net).Bits > 0 {
			spans[idx] = cut.Spans[distinctOf[idx]]
		}
	}
	cut.Spans = nil
	return cut, spans
}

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

// FreeNet6 releases what a compile wrote into an IPv6 network attribute
// and zeroes it. It is safe on a zeroed attribute.
func FreeNet6(attr *layout.ClassifyAttrNet6) {
	freeTable(&attr.Hi.MemoryContext, cellSlice(&attr.Hi.Words))
	freeTable(&attr.Lo.MemoryContext, cellSlice(&attr.Lo.Words))
	freeTable(&attr.Comb.MemoryContext, cellSlice(&attr.Comb.Words))
	*attr = layout.ClassifyAttrNet6{}
}
