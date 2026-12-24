// Package decision compiles ACL class tuples into a first-match decision graph.
package decision

import (
	"fmt"
	"math"
	"math/bits"
	"slices"
)

// Each input field has its own class numbering.
const (
	Device = iota
	Protocol
	SourcePort
	DestinationPort
	Destination
	Source
	axes
)

// Classes holds the number of input classes along each axis.
type Classes [axes]uint32

// Rule covers the product of its class sets. A nil set covers the entire
// axis. Each listed class must be unique and within its axis.
type Rule struct {
	Index uint32
	Match [axes][]uint32
}

// Graph holds offsets into successive levels, ending in first rule indices.
//
// The root combines device, protocol and source port. A destination port
// selects a page of destination address classes. Both addresses use two
// levels, the last byte indexing a shared page of 256 words. Every offset
// is in words from the start of the next level.
type Graph [levels][]uint32

// The root packs three axes. Each address spans two levels.
const (
	rootLevel = iota
	portLevel
	destinationHigh
	destinationLow
	sourceHigh
	sourceLow
	levels
)

const (
	u32Size  = 4
	pageSize = 256

	// Budget the root, pages, cache entries, initial rule indices,
	// per-class lists and workspace that scales with address classes.
	buildBytes = 1 << 30
)

// The compiler caches subtrees by candidate list, pages by content,
// and merges by the two input offsets. All caches die after the build.
type compiler struct {
	Classes   Classes
	Rules     []Rule
	Pages     [levels]pageStore
	Scratch   [levels][]uint32
	Merged    [levels]map[[2]uint32]uint32
	Subtrees  [axes]map[string]uint32
	Columns   [axes]ruleColumns
	Ports     []uint32
	Addresses []uint32
	Leaves    [][pageSize]uint32
	Remaining int
}

// Compile builds one graph for a family. Each field first partitions the
// candidates. Equal sets of candidates share the rest of the computation.
//
// Different sets can still produce identical winners. Sharing the resulting
// pages keeps those subtrees in the graph only once.
func (m Classes) Compile(rules []Rule) (Graph, error) {
	for axis, size := range m {
		if size == 0 || axis < Destination && size > 1<<16 {
			names := [...]string{
				"device", "protocol", "source port", "destination port",
				"destination address", "source address",
			}
			return Graph{}, fmt.Errorf("invalid %s class count %d", names[axis], size)
		}
	}
	root := uint64(m[Device]) * uint64(m[Protocol]) * uint64(m[SourcePort])
	if root+uint64(len(rules)) > buildBytes/u32Size {
		return Graph{}, fmt.Errorf("root of %d words and %d rule indices exceed %d-byte graph build limit", root, len(rules), buildBytes)
	}
	// Each address page needs a buffer of 256 words and a directory
	// entry. Destination classes also index the candidate lists.
	destinationPages, sourcePages := pageCount(m[Destination]), pageCount(m[Source])
	workspace := uint64(destinationPages+sourcePages) * (pageSize + 1) * u32Size
	workspace += (uint64(m[Destination]) + 1) * (bits.UintSize / 8)
	remaining := buildBytes - u32Size*(root+uint64(len(rules)))
	if workspace > remaining {
		return Graph{}, fmt.Errorf("address classes exceed %d-byte graph build limit", buildBytes)
	}
	builder := compiler{
		Classes:   m,
		Rules:     rules,
		Remaining: int(remaining - workspace),
		Pages: [levels]pageStore{
			portLevel:       newPageStore(int(m[DestinationPort])),
			destinationHigh: newPageStore(destinationPages),
			destinationLow:  newPageStore(pageSize),
			sourceHigh:      newPageStore(sourcePages),
			sourceLow:       newPageStore(pageSize),
		},
		Ports:     make([]uint32, m[DestinationPort]),
		Addresses: make([]uint32, destinationPages*pageSize),
		Leaves:    make([][pageSize]uint32, sourcePages),
	}
	return builder.Build(int(root))
}

func pageCount(classes uint32) int {
	return int((uint64(classes) + pageSize - 1) / pageSize)
}

// Build starts with every rule and publishes only pages reachable from
// the finished root.
func (m *compiler) Build(rootSize int) (Graph, error) {
	// The source address selects winners directly on the last axis.
	for axis := range Source {
		m.Columns[axis].Offsets = make([]int, m.Classes[axis]+1)
	}
	for axis := DestinationPort; axis < axes; axis++ {
		m.Subtrees[axis] = map[string]uint32{}
	}
	if err := m.initPages(); err != nil {
		return Graph{}, err
	}
	active := make([]uint32, len(m.Rules))
	for idx := range active {
		active[idx] = uint32(idx)
	}
	root := make([]uint32, rootSize)
	if err := m.fill(Device, active, root); err != nil {
		return Graph{}, err
	}
	graph := Graph{rootLevel: root}
	for level := portLevel; level < levels; level++ {
		graph[level] = m.Pages[level].Compact(graph[level-1])
		m.Pages[level] = pageStore{}
	}
	return graph, nil
}

// reserve debits the build budget. Input class sets, wildcard lists,
// fixed-size scratch space and allocator overhead are outside it.
func (m *compiler) reserve(size int) error {
	if size > m.Remaining {
		return fmt.Errorf("decision graph exceeds %d-byte build limit", buildBytes)
	}
	m.Remaining -= size
	return nil
}

// Each axis reuses a single buffer for its class lists. A child reads
// the parent's candidates while writing into its own buffer.
type ruleColumns struct {
	Offsets []int
	Items   []uint32
	Common  []uint32
}

// Group lists the candidates for each class, keeping wildcards separate.
func (m *ruleColumns) Group(rules []Rule, axis int, active []uint32) {
	clear(m.Offsets)
	m.Common = slices.Grow(m.Common[:0], len(active))
	for _, idx := range active {
		values := rules[idx].Match[axis]
		if values == nil {
			m.Common = append(m.Common, idx)
			continue
		}
		for _, column := range values {
			m.Offsets[column]++
		}
	}
	columns := len(m.Offsets) - 1
	for column := range columns {
		m.Offsets[column+1] += m.Offsets[column]
	}
	count := m.Offsets[columns]
	m.Items = slices.Grow(m.Items[:0], count)[:count]

	// Filling backwards turns each end into its start and keeps rule order.
	for _, idx := range slices.Backward(active) {
		for _, column := range rules[idx].Match[axis] {
			m.Offsets[column]--
			m.Items[m.Offsets[column]] = idx
		}
	}
}

func (m *ruleColumns) Get(column int) []uint32 {
	return m.Items[m.Offsets[column]:m.Offsets[column+1]]
}

// fill budgets the live class lists before expanding any rule.
func (m *compiler) fill(axis int, active, words []uint32) error {
	var count int
	for _, idx := range active {
		count += len(m.Rules[idx].Match[axis])
	}
	size := u32Size * count
	if err := m.reserve(size); err != nil {
		return err
	}
	defer func() { m.Remaining += size }()

	lists := &m.Columns[axis]
	lists.Group(m.Rules, axis, active)
	if axis <= SourcePort {
		return m.fillRoot(axis, words, lists)
	}
	return m.mergeColumns(axis, words, lists)
}

// fillRoot lays out device, protocol and source port in row-major order.
// Each entry leads to a page indexed by destination port.
func (m *compiler) fillRoot(axis int, words []uint32, lists *ruleColumns) error {
	width := len(words) / int(m.Classes[axis])
	for column := range int(m.Classes[axis]) {
		// The tail fits every column and is free after the child returns.
		active := append(lists.Common, lists.Get(column)...)
		if axis < SourcePort {
			row := words[column*width:][:width]
			if err := m.fill(axis+1, active, row); err != nil {
				return err
			}
			continue
		}
		offset, err := m.subtree(DestinationPort, active)
		if err != nil {
			return err
		}
		words[column] = offset
	}
	return nil
}

// mergeColumns builds the wildcard subtree once. Each class keeps the
// earlier of the wildcard winner and its own winner for every suffix.
func (m *compiler) mergeColumns(axis int, words []uint32, lists *ruleColumns) error {
	level := destinationHigh
	if axis == Destination {
		level = sourceHigh
	}
	base, err := m.subtree(axis+1, lists.Common)
	if err != nil {
		return err
	}
	for column := range int(m.Classes[axis]) {
		extra := lists.Get(column)
		words[column] = base
		if len(extra) == 0 {
			continue
		}
		offset, err := m.subtree(axis+1, extra)
		if err != nil {
			return err
		}
		words[column], err = m.merge(level, base, offset)
		if err != nil {
			return err
		}
	}
	return nil
}

// subtree returns the offset reached by a prefix with the given candidates.
func (m *compiler) subtree(axis int, active []uint32) (uint32, error) {
	if len(active) == 0 && axis >= Destination {
		return 0, nil
	}
	key := bytesOf(active)
	if offset, ok := m.Subtrees[axis][string(key)]; ok {
		return offset, nil
	}
	if err := m.reserve(len(key) + u32Size); err != nil {
		return 0, err
	}
	offset, err := m.buildSubtree(axis, active)
	if err == nil {
		m.Subtrees[axis][string(key)] = offset
	}
	return offset, err
}

func (m *compiler) buildSubtree(axis int, active []uint32) (uint32, error) {
	switch axis {
	case DestinationPort:
		if err := m.fill(DestinationPort, active, m.Ports); err != nil {
			return 0, err
		}
		return m.intern(portLevel, m.Ports)
	case Destination:
		return m.destinations(active)
	case Source:
		return m.winners(active)
	default:
		return 0, fmt.Errorf("unexpected axis %d below the root", axis)
	}
}

// destinations splits the destination classes into pages.
// Each low byte selects the subtree for the matching sources.
func (m *compiler) destinations(active []uint32) (uint32, error) {
	if err := m.fill(Destination, active, m.Addresses); err != nil {
		return 0, err
	}
	offsets := m.Scratch[destinationHigh]
	for idx := range offsets {
		page := m.Addresses[idx*pageSize:][:pageSize]
		offset, err := m.intern(destinationLow, page)
		if err != nil {
			return 0, err
		}
		offsets[idx] = offset
	}
	return m.intern(destinationHigh, offsets)
}

// winners paints only pages that have an exception to the wildcard
// winner. Untouched pages share one prefilled row.
func (m *compiler) winners(active []uint32) (uint32, error) {
	fallback := uint32(math.MaxUint32)
	for _, idx := range active {
		if m.Rules[idx].Match[Source] == nil {
			fallback = min(fallback, m.Rules[idx].Index)
		}
	}
	var blank [pageSize]uint32
	for idx := range blank {
		blank[idx] = fallback
	}
	offsets := m.Scratch[sourceHigh]
	shared, err := m.intern(sourceLow, blank[:])
	if err != nil {
		return 0, err
	}
	for idx := range m.Leaves {
		offsets[idx] = shared
	}
	for _, idx := range active {
		rule := &m.Rules[idx]
		if rule.Index >= fallback {
			continue
		}
		for _, value := range rule.Match[Source] {
			high, low := value/pageSize, value%pageSize
			if offsets[high] == shared {
				m.Leaves[high] = blank
				offsets[high] = math.MaxUint32
			}
			m.Leaves[high][low] = min(m.Leaves[high][low], rule.Index)
		}
	}
	for idx := range m.Leaves {
		if offsets[idx] == shared {
			continue
		}
		offsets[idx], err = m.intern(sourceLow, m.Leaves[idx][:])
		if err != nil {
			return 0, err
		}
	}
	return m.intern(sourceHigh, offsets)
}
