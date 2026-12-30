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
	attr         *layout.ClassifyAttrNet6
	entity       *layout.CpEntity
	name         string
	hi, lo       intervals[uint64]
	sweep        *net6Sweep
	highRegions  []uint32
	regionValues []uint32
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

// CompileNet6 builds both interval indexes and the join table in child
// contexts of the entity. A failure leaves the attribute zeroed.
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

// PrepareNet6 computes the stage before the caller chooses equivalent
// output classes. Only the subsequent commit allocates shared memory.
//
// Each network covers a rectangle of high and low intervals. Sweeping
// the high intervals gives one region per distinct set of covering
// networks, so rule membership can be computed without a dense table.
func PrepareNet6(rules []Net6Rule, attr *layout.ClassifyAttrNet6, entity *layout.CpEntity, name string) (*PendingNet6, error) {
	*attr = layout.ClassifyAttrNet6{}
	unique, networks, err := normalizeNet6Rules(rules)
	if err != nil {
		return nil, err
	}
	groups, firsts := groupRules(len(rules), func(idx int) ([]uint32, bool) {
		return networks.Get(uint32(idx)), rules[idx].Absent
	}, foldID)

	hi := cutHalves(unique, func(net network6) half { return net.Hi })
	lo := cutHalves(unique, func(net network6) half { return net.Lo })
	if lo.ClassCount > Net6RowMark {
		return nil, errNet6Classes
	}
	sweep := newNet6Sweep(hi, lo)
	hi.Spans, lo.Spans = nil, nil
	highRegions := make([]uint32, hi.ClassCount)
	if err := sweep.NumberRegions(highRegions); err != nil {
		return nil, err
	}
	regions := sweep.NetRegions()

	regionValues := make([]uint32, sweep.RegionCount)
	refiner := newRefiner(sweep.RegionCount)
	for _, first := range firsts {
		ids := networks.Get(first)
		if slices.Contains(ids, net6Any) {
			continue
		}
		refiner.NewGeneration()
		for _, id := range ids {
			for _, region := range regions.Get(id) {
				regionValues[region] = refiner.Touch(regionValues[region])
			}
		}
	}
	numbers, count := refiner.Numbers()
	for region := range regionValues {
		regionValues[region] = numbers[regionValues[region]]
	}

	stage := newStage(groups, len(firsts), count, func(group uint32, builder *stageBuilder) {
		ids := networks.Get(firsts[group])
		if slices.Contains(ids, net6Any) {
			for _, value := range regionValues {
				builder.Reach(value)
			}
			return
		}
		for _, id := range ids {
			for _, region := range regions.Get(id) {
				builder.Reach(regionValues[region])
			}
		}
	})

	return &PendingNet6{
		stage: stage, attr: attr, entity: entity, name: name,
		hi: hi, lo: lo, sweep: sweep,
		highRegions: highRegions, regionValues: regionValues,
	}, nil
}

// Commit writes the two indexes and the rows they share. A failure frees
// the entire attribute.
//
// A supplied map must cover every original class and keep the top two
// bits clear. It applies before equivalent rows and columns are merged.
func (m *PendingNet6) Commit(classes []uint32) (err error) {
	defer func() {
		if err != nil {
			FreeNet6(m.attr)
		}
	}()
	if classes != nil {
		if err := m.remap(classes); err != nil {
			return err
		}
	}
	join, err := m.buildJoin(classes != nil)
	if err != nil {
		return err
	}
	return m.publish(join)
}

func (m *PendingNet6) remap(classes []uint32) error {
	for idx, value := range m.regionValues {
		if int(value) >= len(classes) || classes[value] >= Net6RowMark {
			return fmt.Errorf("invalid IPv6 mapping for class %d: %w", value, ErrInvalidRule)
		}
		m.regionValues[idx] = classes[value]
	}
	return nil
}

func (m *PendingNet6) publish(join net6Join) error {
	attr := m.attr
	if err := join.Table.Commit(attr, m.entity, leafName(m.name, "comb")); err != nil {
		return err
	}
	var err error
	attr.HiShift, err = buildNet6Index(&attr.Hi, m.entity, leafName(m.name, "hi"), m.hi, join.High)
	if err != nil {
		return err
	}
	if attr.Rows == 0 {
		m.lo.Starts, m.lo.Classes = m.lo.Starts[:1], []uint32{0}
		join.Low = nil
	}
	attr.LoShift, err = buildNet6Index(&attr.Lo, m.entity, leafName(m.name, "lo"), m.lo, join.Low)
	return err
}

// net6Any matches every region and adds no boundaries to either index.
const net6Any = none

// normalizeNet6Rules stores each masked network once. The ID lists keep
// rule order and repetitions, so equal lists still form the same groups.
func normalizeNet6Rules(rules []Net6Rule) ([]network6, lists, error) {
	total := 0
	for _, rule := range rules {
		if !rule.Absent {
			total += len(rule.Networks)
		}
	}
	networks := lists{Offsets: make([]int, len(rules)+1), Items: make([]uint32, 0, total)}
	numbers := map[network6]uint32{{}: net6Any}
	var unique []network6
	for idx, rule := range rules {
		networks.Offsets[idx] = len(networks.Items)
		if rule.Absent {
			continue
		}
		for _, network := range rule.Networks {
			hi, hiOK := newHalf(binary.BigEndian.Uint64(network.Addr[:8]), binary.BigEndian.Uint64(network.Mask[:8]))
			lo, loOK := newHalf(binary.BigEndian.Uint64(network.Addr[8:]), binary.BigEndian.Uint64(network.Mask[8:]))
			if !hiOK || !loOK {
				return nil, lists{}, fmt.Errorf("rule %d: mask %x has a half that is not a prefix: %w", idx, network.Mask, ErrInvalidRule)
			}
			masked := network6{Hi: hi, Lo: lo}
			number, ok := numbers[masked]
			if !ok {
				number = uint32(len(unique))
				numbers[masked] = number
				unique = append(unique, masked)
			}
			networks.Items = append(networks.Items, number)
		}
	}
	networks.Offsets[len(rules)] = len(networks.Items)
	return unique, networks, nil
}

// newHalf returns the half of an address and a mask, and whether the
// mask is a prefix.
func newHalf(address, mask uint64) (half, bool) {
	length := bits.LeadingZeros64(^mask)
	return half{From: address & mask, Bits: uint8(length)}, mask == ^uint64(0)<<(64-length)
}

// cutHalves records a span per original network. Equal prefixes share
// one span and an unmasked half covers every interval.
func cutHalves(nets []network6, halfOf func(network6) half) intervals[uint64] {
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
	cut.Spans = spans
	return cut
}

// FreeNet6 releases both indexes and the join table, even on partial builds.
func FreeNet6(attr *layout.ClassifyAttrNet6) {
	freeTable(&attr.Hi.MemoryContext, cellSlice(&attr.Hi.Words))
	freeTable(&attr.Lo.MemoryContext, cellSlice(&attr.Lo.Words))
	freeTable(&attr.Comb.MemoryContext, cellSlice(&attr.Comb.Words))
	*attr = layout.ClassifyAttrNet6{}
}
