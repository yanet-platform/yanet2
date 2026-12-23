// Package decision compiles ACL class tuples into a first-match decision graph.
package decision

import (
	"fmt"
	"math"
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
	u32Size    = 4
	pageSize   = 256
	maxClasses = pageSize * pageSize

	// Budget the root, pages, cache entries, initial rule indices and
	// per-class lists, including pages discarded during compaction.
	buildBytes = 1 << 30
)

// The compiler caches subtrees by candidate list, pages by content,
// and merges by the two input offsets. All caches die after the build.
type compiler struct {
	Classes   Classes
	Rules     []Rule
	Graph     Graph
	Widths    [levels]int
	Offsets   [levels]map[string]uint32
	Merged    [levels]map[[2]uint32]uint32
	Subtrees  [axes]map[string]uint32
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
		if size == 0 || size > maxClasses {
			names := [...]string{
				"device", "protocol", "source port", "destination port",
				"destination address", "source address",
			}
			return Graph{}, fmt.Errorf("%s has %d classes, expected 1 to %d", names[axis], size, maxClasses)
		}
	}
	root := uint64(m[Device]) * uint64(m[Protocol]) * uint64(m[SourcePort])
	if root+uint64(len(rules)) > buildBytes/u32Size {
		return Graph{}, fmt.Errorf("root of %d words and %d rule indices exceed %d-byte graph build limit", root, len(rules), buildBytes)
	}
	builder := compiler{
		Classes:   m,
		Rules:     rules,
		Remaining: buildBytes - u32Size*(int(root)+len(rules)),
		Widths: [levels]int{
			rootLevel:       int(root),
			portLevel:       int(m[DestinationPort]),
			destinationHigh: pageCount(m[Destination]),
			destinationLow:  pageSize,
			sourceHigh:      pageCount(m[Source]),
			sourceLow:       pageSize,
		},
		Leaves: make([][pageSize]uint32, pageCount(m[Source])),
	}
	return builder.Build()
}

func pageCount(classes uint32) int {
	return (int(classes) + pageSize - 1) / pageSize
}

// Build starts with every rule and publishes only pages reachable from
// the finished root.
func (m *compiler) Build() (Graph, error) {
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
	m.Graph[rootLevel] = make([]uint32, m.Widths[rootLevel])
	if err := m.fill(Device, active, m.Graph[rootLevel]); err != nil {
		return Graph{}, err
	}
	m.compact()
	return m.Graph, nil
}

// reserve debits the build budget. Input class sets, wildcard lists,
// scratch space and allocator overhead are outside this accounting.
func (m *compiler) reserve(size int) error {
	if size > m.Remaining {
		return fmt.Errorf("decision graph exceeds %d-byte build limit", buildBytes)
	}
	m.Remaining -= size
	return nil
}

// fill separates rules covering the whole axis from rules specific to
// each class. The class lists live only until this part of the graph is built.
func (m *compiler) fill(axis int, active, words []uint32) error {
	columns := make([][]uint32, m.Classes[axis])
	var common []uint32
	temporary := 0
	defer func() { m.Remaining += temporary }()
	for _, idx := range active {
		values := m.Rules[idx].Match[axis]
		if values == nil {
			common = append(common, idx)
			continue
		}
		size := u32Size * len(values)
		if err := m.reserve(size); err != nil {
			return err
		}
		temporary += size
		for _, column := range values {
			columns[column] = append(columns[column], idx)
		}
	}

	if axis <= SourcePort {
		return m.fillRoot(axis, words, common, columns)
	}
	return m.mergeColumns(axis, words, common, columns)
}

// fillRoot lays out device, protocol and source port in row-major order.
// Each entry leads to a page indexed by destination port.
func (m *compiler) fillRoot(axis int, words, common []uint32, columns [][]uint32) error {
	width := len(words) / len(columns)
	for column, extra := range columns {
		active := append(common, extra...)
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
func (m *compiler) mergeColumns(axis int, words, common []uint32, columns [][]uint32) error {
	level := destinationHigh
	if axis == Destination {
		level = sourceHigh
	}
	base, err := m.subtree(axis+1, common)
	if err != nil {
		return err
	}
	for column, extra := range columns {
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
		ports := make([]uint32, m.Widths[portLevel])
		if err := m.fill(DestinationPort, active, ports); err != nil {
			return 0, err
		}
		return m.intern(portLevel, ports)
	case Destination:
		return m.destinations(active)
	case Source:
		return m.winners(active)
	default:
		return 0, fmt.Errorf("unexpected axis %d below the root", axis)
	}
}

// destinations splits the destination classes into pages by high byte.
// Each low byte selects the subtree for the matching sources.
func (m *compiler) destinations(active []uint32) (uint32, error) {
	count := m.Widths[destinationHigh]
	words := make([]uint32, count*pageSize)
	if err := m.fill(Destination, active, words); err != nil {
		return 0, err
	}
	var offsets [pageSize]uint32
	for idx := range count {
		page := words[idx*pageSize:][:pageSize]
		offset, err := m.intern(destinationLow, page)
		if err != nil {
			return 0, err
		}
		offsets[idx] = offset
	}
	return m.intern(destinationHigh, offsets[:count])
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
	var touched [pageSize]bool
	var offsets [pageSize]uint32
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
			if !touched[high] {
				m.Leaves[high] = blank
				touched[high] = true
			}
			m.Leaves[high][low] = min(m.Leaves[high][low], rule.Index)
		}
	}
	for idx := range m.Leaves {
		if !touched[idx] {
			continue
		}
		offsets[idx], err = m.intern(sourceLow, m.Leaves[idx][:])
		if err != nil {
			return 0, err
		}
	}
	return m.intern(sourceHigh, offsets[:len(m.Leaves)])
}
