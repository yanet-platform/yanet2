//go:build linux && (amd64 || arm64)

// Package decision compiles ACL class tuples into a first-match decision graph.
package decision

import (
	"fmt"
	"math"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
)

// Rule covers the product of its class sets. A nil set covers the entire
// axis. Each listed class must be unique and within its axis.
type Rule struct {
	Index uint32
	Match [axes][]uint32
}

// Budget the root, pages, cache entries, initial rule indices,
// per-class lists and workspace that scales with address classes.
const maxBuildBytes = 1 << 30

// The compiler caches subtrees by candidate list, pages by content,
// and merges by the two input offsets.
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
	Limit     int
	Remaining int
	CacheSize int
}

// Compile builds one graph for a family. Each field first partitions the
// candidates. Equal sets of candidates share the rest of the computation.
//
// Different sets can still produce identical winners. Sharing the resulting
// pages keeps those subtrees in the graph only once.
func (m Classes) Compile(rules []Rule) (Graph, error) {
	return m.CompileWithBudget(rules, maxBuildBytes)
}

// CompileWithBudget can further restrict the per-family build budget.
func (m Classes) CompileWithBudget(rules []Rule, buildBytes uint64) (Graph, error) {
	buildBytes = min(buildBytes, maxBuildBytes)
	if err := m.validate(); err != nil {
		return Graph{}, err
	}
	root := uint64(m[Device]) * uint64(m[Protocol]) * uint64(m[SourcePort])
	initialWords := root + uint64(len(rules))
	if initialWords > buildBytes/uint64(wordBytes) {
		return Graph{}, fmt.Errorf(
			"root of %d words and %d rule indices exceed %d-byte graph build limit",
			root,
			len(rules),
			buildBytes,
		)
	}
	remaining := buildBytes - uint64(wordBytes)*initialWords
	workspace := m.addressWorkspaceBytes()
	if workspace > remaining {
		return Graph{}, fmt.Errorf("address classes exceed %d-byte graph build limit", buildBytes)
	}
	destinationPages, sourcePages := pageCount(m[Destination]), pageCount(m[Source])
	builder := compiler{
		Classes:   m,
		Rules:     rules,
		Limit:     int(buildBytes),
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

// Build starts with every rule and publishes only pages reachable from
// the finished root.
func (m *compiler) Build(rootSize int) (Graph, error) {
	// The source address selects winners directly on the last axis.
	for axis, count := range m.Classes {
		if axis != Source {
			m.Columns[axis].Offsets = make([]int, int(count)+1)
		}
	}
	for _, axis := range [...]int{DestinationPort, Destination, Source} {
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

	// Candidate lists and cached decisions are dead before the first copy.
	clear(m.Columns[:])
	clear(m.Subtrees[:])
	clear(m.Merged[:])
	m.Remaining += m.CacheSize

	graph := Graph{Classes: m.Classes}
	graph.Levels[rootLevel] = root
	for level := portLevel; level < levels; level++ {
		words, err := m.compact(level, graph.Levels[level-1])
		if err != nil {
			return Graph{}, err
		}
		graph.Levels[level] = words
	}
	return graph, nil
}

// reserve debits the build budget. Input class sets, wildcard lists,
// fixed-size scratch space and allocator overhead are outside it.
func (m *compiler) reserve(size int) error {
	if size > m.Remaining {
		return fmt.Errorf("decision graph exceeds %d-byte build limit", m.Limit)
	}
	m.Remaining -= size
	return nil
}

// reserveCache charges reusable buffers and cached decisions until compaction.
func (m *compiler) reserveCache(size int) error {
	if err := m.reserve(size); err != nil {
		return err
	}
	m.CacheSize += size
	return nil
}

// fill keeps one candidate buffer per axis across sibling branches.
func (m *compiler) fill(axis int, active, words []uint32) error {
	var count int
	for _, idx := range active {
		count += len(m.Rules[idx].Match[axis])
	}
	lists := &m.Columns[axis]
	if growth := count - cap(lists.Items); growth > 0 {
		if err := m.reserveCache(growth * wordBytes); err != nil {
			return err
		}
		// Allocate exactly the charged capacity. Grouping rewrites every entry.
		lists.Items = make([]uint32, count)
	}
	lists.Group(m.Rules, axis, active)
	switch axis {
	case Device:
		return m.fillRoot(Protocol, lists, words)
	case Protocol:
		return m.fillRoot(SourcePort, lists, words)
	case SourcePort:
		return m.fillRoot(DestinationPort, lists, words)
	case DestinationPort:
		return m.mergeColumns(Destination, destinationHigh, lists, words)
	case Destination:
		return m.mergeColumns(Source, sourceHigh, lists, words)
	default:
		return fmt.Errorf("unexpected axis %d for candidate lists", axis)
	}
}

// fillRoot lays out device, protocol and source port in row-major order.
// Each entry leads to a page indexed by destination port.
func (m *compiler) fillRoot(nextAxis int, lists *ruleColumns, words []uint32) error {
	width := len(words) / lists.Count()
	for column := range lists.Count() {
		// The tail fits every column and is free after the child returns.
		active := append(lists.Common, lists.Get(column)...)
		if nextAxis != DestinationPort {
			row := words[column*width:][:width]
			if err := m.fill(nextAxis, active, row); err != nil {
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
func (m *compiler) mergeColumns(axis, level int, lists *ruleColumns, words []uint32) error {
	base, err := m.subtree(axis, lists.Common)
	if err != nil {
		return err
	}
	for column := range lists.Count() {
		extra := lists.Get(column)
		words[column] = base
		if len(extra) == 0 {
			continue
		}
		offset, err := m.subtree(axis, extra)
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
	if len(active) == 0 && isAddress(axis) {
		return emptySubtree, nil
	}
	key := bytesOf(active)
	if offset, ok := m.Subtrees[axis][string(key)]; ok {
		return offset, nil
	}
	if err := m.reserveCache(len(key) + wordBytes); err != nil {
		return 0, err
	}
	offset, err := m.buildSubtree(axis, active)
	if err != nil {
		return 0, err
	}
	m.Subtrees[axis][string(key)] = offset
	return offset, nil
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

func (m *compiler) wildcardWinner(active []uint32) uint32 {
	winner := classify.InvalidRule
	for _, idx := range active {
		rule := &m.Rules[idx]
		if rule.Match[Source] == nil {
			winner = min(winner, rule.Index)
		}
	}
	return winner
}

// winners shares a page of wildcard winners until an earlier rule
// overrides a slot. Only pages with overrides need a private copy.
func (m *compiler) winners(active []uint32) (uint32, error) {
	fallback := m.wildcardWinner(active)
	var defaultPage [pageSize]uint32
	for idx := range defaultPage {
		defaultPage[idx] = fallback
	}
	shared, err := m.intern(sourceLow, defaultPage[:])
	if err != nil {
		return 0, err
	}
	offsets := m.Scratch[sourceHigh]
	for idx := range offsets {
		offsets[idx] = shared
	}

	// A pending page has no offset until all its winners are known.
	const pending = math.MaxUint32
	for _, idx := range active {
		rule := &m.Rules[idx]
		if rule.Index >= fallback {
			continue
		}
		for _, value := range rule.Match[Source] {
			page, slot := int(value)/pageSize, int(value)%pageSize
			if offsets[page] == shared {
				m.Leaves[page] = defaultPage
				offsets[page] = pending
			}
			m.Leaves[page][slot] = min(m.Leaves[page][slot], rule.Index)
		}
	}
	for idx, offset := range offsets {
		if offset != pending {
			continue
		}
		offsets[idx], err = m.intern(sourceLow, m.Leaves[idx][:])
		if err != nil {
			return 0, err
		}
	}
	return m.intern(sourceHigh, offsets)
}
