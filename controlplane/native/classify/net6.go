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

// Net6RowMark marks a high half value that selects a join table row.
const Net6RowMark = 1 << layout.Net6RowBit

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

// join applies the final class numbers before comparing rows and columns.
func (m *PendingNet6) join(classes []uint32) (net6Join, error) {
	if classes != nil {
		for idx, value := range m.regionValues {
			if int(value) >= len(classes) || classes[value] >= Net6RowMark {
				return net6Join{}, fmt.Errorf("invalid IPv6 mapping for class %d: %w", value, ErrInvalidRule)
			}
			m.regionValues[idx] = classes[value]
		}
	}
	if m.sweep.RowCount == 0 {
		return net6Join{}, nil
	}
	if classes != nil {
		return mergeNet6Rows(m.writeRows)
	}
	return net6Join{
		Rows:      m.sweep.RowCount,
		Columns:   m.sweep.Columns,
		WriteRows: m.writeRows,
	}, nil
}

func (m *PendingNet6) commit(classes []uint32) error {
	join, err := m.join(classes)
	if err != nil {
		return err
	}
	attr := m.attr
	if join.Rows != 0 {
		if err := join.Commit(attr, m.entity, leafName(m.name, "comb")); err != nil {
			return err
		}
	}
	// Each sweep restores the original row numbers. Apply the final
	// mapping after the last pass, including rows reduced to one class.
	for idx, row := range m.rows {
		if row&Net6RowMark == 0 {
			m.rows[idx] = m.regionValues[row]
		} else if join.RowMap != nil {
			m.rows[idx] = join.RowMap[row&layout.Net6Offset]
		}
	}
	attr.HiShift, err = buildNet6Index(&attr.Hi, m.entity, leafName(m.name, "hi"), m.hi, m.rows)
	if err != nil {
		return err
	}
	if join.Rows == 0 {
		m.lo.Starts, m.lo.Classes = m.lo.Starts[:1], []uint32{0}
	}
	attr.LoShift, err = buildNet6Index(&attr.Lo, m.entity, leafName(m.name, "lo"), m.lo, join.ColumnMap)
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
