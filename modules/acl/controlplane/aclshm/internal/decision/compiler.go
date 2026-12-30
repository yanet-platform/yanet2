//go:build linux && (amd64 || arm64)

package decision

import "github.com/yanet-platform/yanet2/controlplane/native/classify"

// Compile builds the first-match graph for one address family.
func (m Classes) Compile(alternatives []Alternative) (Graph, error) {
	return m.CompileWithBudget(alternatives, maxBuildBytes)
}

// CompileWithBudget can further restrict the per-family build budget.
func (m Classes) CompileWithBudget(alternatives []Alternative, buildBytes uint64) (Graph, error) {
	if err := m.validate(); err != nil {
		return Graph{}, err
	}
	rootSize, budget, err := m.buildBudget(len(alternatives), buildBytes)
	if err != nil {
		return Graph{}, err
	}
	pages, err := newPageTable(m, budget)
	if err != nil {
		return Graph{}, err
	}
	root := make([]uint32, rootSize)
	builder, err := newCompiler(m, alternatives, pages)
	if err != nil {
		return Graph{}, err
	}
	if err := builder.BuildRoot(root); err != nil {
		return Graph{}, err
	}
	return pages.Compact(m, root)
}

// A compiler lives only until the root is complete. Each field reuses
// its own candidate lists while the parent lists remain in use.
type compiler struct {
	pages        *pageTable
	alternatives []Alternative
	columns      [axes]columns

	destinationPorts rowBuilder
	destinations     rowBuilder
	sources          rowBuilder
}

func newCompiler(classes Classes, alternatives []Alternative, pages *pageTable) (*compiler, error) {
	m := &compiler{pages: pages, alternatives: alternatives}
	m.destinationPorts = pages.Rows(portLevel, m.buildPorts)
	m.destinations = pages.Rows(destinationHigh, m.buildDestinations)
	m.sources = pages.Rows(sourceHigh, m.buildSources)
	for axis, count := range classes {
		if err := m.columns[axis].Init(axis, count, alternatives, &pages.Budget); err != nil {
			return nil, err
		}
		if axis != Source {
			m.columns[axis].Offsets = make([]int, int(count)+1)
		}
	}
	return m, nil
}

// BuildRoot lays out device, protocol and source port in row-major order.
func (m *compiler) BuildRoot(root []uint32) error {
	active := make([]uint32, len(m.alternatives))
	for idx := range active {
		active[idx] = uint32(idx)
	}
	return m.fillRoot(root, []int{Device, Protocol, SourcePort}, active)
}

// Each class selects one contiguous block of the remaining root fields.
// Adjacent classes with identical changes share the entire block.
func (m *compiler) fillRoot(words []uint32, fields []int, active []uint32) error {
	lists, err := m.partition(fields[0], active)
	if err != nil {
		return err
	}
	width := len(words) / lists.Count
	for column := range lists.Count {
		start := column * width
		block := words[start : start+width]
		if lists.SameAsPrevious(column) {
			copy(block, words[start-width:start])
			continue
		}
		candidates := lists.Candidates(column, lists.Wildcards())
		if len(fields) > 1 {
			if err := m.fillRoot(block, fields[1:], candidates); err != nil {
				return err
			}
			continue
		}
		offset, err := m.destinationPorts.Offset(candidates)
		if err != nil {
			return err
		}
		block[0] = offset
	}
	return nil
}

func (m *compiler) buildPorts(active []uint32) (uint32, error) {
	ports, err := m.partition(DestinationPort, active)
	if err != nil {
		return 0, err
	}
	if err := m.fillRow(m.pages.Ports, ports, &m.destinations); err != nil {
		return 0, err
	}
	return m.pages.StorePorts()
}

func (m *compiler) buildDestinations(active []uint32) (uint32, error) {
	destinations, err := m.partition(Destination, active)
	if err != nil {
		return 0, err
	}
	if err := m.fillRow(m.pages.Destinations, destinations, &m.sources); err != nil {
		return 0, err
	}
	return m.pages.StoreDestinations()
}

// fillRow builds the wildcard answer once. Each class takes the earlier
// of that answer and its own for every combination of remaining fields.
func (m *compiler) fillRow(words []uint32, lists *columns, next *rowBuilder) error {
	common, err := next.Offset(lists.Wildcards())
	if err != nil {
		return err
	}
	for column := range lists.Count {
		if lists.SameAsPrevious(column) {
			words[column] = words[column-1]
			continue
		}
		specific := lists.Candidates(column, nil)
		words[column] = common
		if len(specific) == 0 {
			continue
		}
		offset, err := next.Offset(specific)
		if err != nil {
			return err
		}
		words[column], err = m.pages.Minimum(next.Level, common, offset)
		if err != nil {
			return err
		}
	}
	return nil
}

// buildSources resolves the final field directly to original rule indices.
// Each source group only needs the earliest of its active rules.
func (m *compiler) buildSources(active []uint32) (uint32, error) {
	sources := &m.columns[Source]
	sources.Select(active)
	fallback := m.firstRule(sources.Wildcards())
	if err := m.pages.BeginSources(fallback); err != nil {
		return 0, err
	}

	// The earliest dense group wins everywhere except its holes and
	// any classes claimed by a higher-priority sparse rule.
	cover := &group{FirstRule: fallback}
	for _, side := range sources.Active {
		side.FirstRule = m.firstRule(side.Members)
		if side.Flipped && side.FirstRule < cover.FirstRule {
			cover = side
		}
	}
	if cover.Flipped {
		m.pages.CoverSources(cover.FirstRule, sources.Count, cover.Values)
	}
	for _, side := range sources.Active {
		if side.FirstRule >= fallback || side == cover {
			continue
		}
		if side.Flipped {
			m.pages.FillHoles(cover.Values, side.Values, side.FirstRule)
			continue
		}
		for _, source := range side.Values {
			m.pages.UpdateSource(source, side.FirstRule)
		}
	}
	return m.pages.StoreSources()
}

func (m *compiler) firstRule(members []uint32) uint32 {
	first := classify.InvalidRule
	for _, idx := range members {
		first = min(first, m.alternatives[idx].RuleIndex)
	}
	return first
}
