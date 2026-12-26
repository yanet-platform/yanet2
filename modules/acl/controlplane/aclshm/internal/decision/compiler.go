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
	builder := newCompiler(m, alternatives, pages)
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

func newCompiler(classes Classes, alternatives []Alternative, pages *pageTable) *compiler {
	m := &compiler{pages: pages, alternatives: alternatives}
	m.destinationPorts = pages.Rows(portLevel, m.buildPorts)
	m.destinations = pages.Rows(destinationHigh, m.buildDestinations)
	m.sources = pages.Rows(sourceHigh, m.buildSources)
	for axis, count := range classes {
		if axis != Source {
			m.columns[axis].Offsets = make([]int, int(count)+1)
		}
	}
	return m
}

// BuildRoot lays out device, protocol and source port in row-major order.
func (m *compiler) BuildRoot(root []uint32) error {
	active := make([]uint32, len(m.alternatives))
	for idx := range active {
		active[idx] = uint32(idx)
	}
	devices, err := m.partition(Device, active)
	if err != nil {
		return err
	}
	var idx int
	for device := range devices.Count() {
		protocols, err := m.partition(Protocol, devices.Candidates(device))
		if err != nil {
			return err
		}
		for protocol := range protocols.Count() {
			sourcePorts, err := m.partition(SourcePort, protocols.Candidates(protocol))
			if err != nil {
				return err
			}
			for port := range sourcePorts.Count() {
				offset, err := m.destinationPorts.Offset(sourcePorts.Candidates(port))
				if err != nil {
					return err
				}
				root[idx] = offset
				idx++
			}
		}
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
	common, err := next.Offset(lists.Common)
	if err != nil {
		return err
	}
	for column := range lists.Count() {
		specific := lists.Specific(column)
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
func (m *compiler) buildSources(active []uint32) (uint32, error) {
	fallback := classify.InvalidRule
	for _, idx := range active {
		alternative := &m.alternatives[idx]
		if alternative.Match[Source].IsAny() {
			fallback = min(fallback, alternative.RuleIndex)
		}
	}
	if err := m.pages.BeginSources(fallback); err != nil {
		return 0, err
	}
	for _, idx := range active {
		alternative := &m.alternatives[idx]
		if alternative.RuleIndex >= fallback {
			continue
		}
		for _, source := range alternative.Match[Source] {
			m.pages.UpdateSource(source, alternative.RuleIndex)
		}
	}
	return m.pages.StoreSources()
}
