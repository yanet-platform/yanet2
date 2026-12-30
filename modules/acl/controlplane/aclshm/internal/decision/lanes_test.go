//go:build linux && (amd64 || arm64)

package decision_test

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm/internal/decision"
)

// laneLookup decodes the published words independently of the compiler.
func laneLookup(lanes *decision.Lanes, key decision.Classes) uint32 {
	const width = uint32(layout.AclLaneCount)
	for axis, class := range key {
		key[axis] = lanes.Maps[axis][class]
	}
	device := key[decision.Device] * lanes.ServiceWidth
	selector := key[decision.Protocol] + key[decision.SourcePort] + key[decision.DestinationPort]
	row := lanes.Services[device+selector]
	descriptor := lanes.Destinations[row+key[decision.Destination]]
	lane := descriptor % width
	codes := lanes.Codes[key[decision.Source]*lanes.CodeWords:]
	var column uint32
	if lanes.CodeWords == width {
		column = codes[lane]
	} else {
		column = codes[lane/2] >> (16 * (lane % 2)) & math.MaxUint16
	}
	return lanes.Answers[descriptor-lane+column]
}

// Test_Graph_LaneFirstMatch verifies that sharing source codes across rows
// preserves the lowest original rule number and misses for every tuple.
func Test_Graph_LaneFirstMatch(t *testing.T) {
	classes := decision.Classes{3, 3, 3, 4, 5, 6}
	rules := []decision.Alternative{
		{RuleIndex: 7, Match: match{decision.Source: {1, 3}, decision.Destination: {1, 4}}},
		{RuleIndex: 1, Match: match{decision.Device: {1}, decision.Protocol: {1}, decision.SourcePort: {0, 2}, decision.DestinationPort: {2}, decision.Source: {1, 2}}},
		{RuleIndex: 4, Match: match{decision.Protocol: {0, 1}, decision.DestinationPort: {1, 2}, decision.Source: {2, 4}}},
		{RuleIndex: 4, Match: match{decision.Protocol: {2}, decision.Source: {3, 5}}},
		{RuleIndex: 0, Match: match{decision.Source: {0}}},
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	lanes, err := graph.CompileLanes([]uint32{0, 1, 2}, math.MaxUint64)
	require.NoError(t, err)
	require.Equal(t, lanes.Maps[decision.Device][0], lanes.Maps[decision.Device][2])
	require.Equal(t, lanes.Maps[decision.Destination][1], lanes.Maps[decision.Destination][4])
	require.True(t, slices.ContainsFunc(lanes.Destinations, func(descriptor uint32) bool {
		return descriptor%uint32(layout.AclLaneCount) != 0
	}), "different answer rows should use multiple lanes")

	var key decision.Classes
	var visit func(int)
	visit = func(axis int) {
		if axis == len(key) {
			require.Equal(t, firstMatch(rules, key), laneLookup(lanes, key), "classes %v", key)
			return
		}
		for class := range classes[axis] {
			key[axis] = class
			visit(axis + 1)
		}
	}
	visit(0)
}

// Test_Graph_LaneSplits verifies that scoring cuts preserves every answer
// when a class empties or its last source has a distinct winner.
func Test_Graph_LaneSplits(t *testing.T) {
	const page = uint32(layout.AclGraphPageSize)
	const sources = 2*page + 3
	// The first page is shared. On the second row, the following pages
	// change the most frequent answer from a miss to a matching rule.
	var tail decision.ClassSet
	for source := page; source < sources; source++ {
		tail = append(tail, source)
	}
	for _, tc := range []struct {
		name    string
		classes decision.Classes
		rules   []decision.Alternative
	}{
		{
			name:    "last source keeps the only remaining class number",
			classes: decision.Classes{1, 1, 1, 1, 2, 3},
			rules: []decision.Alternative{
				{RuleIndex: 0, Match: match{decision.Source: {0}}},
				{RuleIndex: 1, Match: match{decision.Destination: {1}, decision.Source: {1}}},
			},
		},
		{
			name:    "shared page with different defaults and a partial last page",
			classes: decision.Classes{1, 1, 1, 1, 4, sources},
			rules: []decision.Alternative{
				{RuleIndex: 0, Match: match{
					decision.Destination: {0, 1, 2},
					decision.Source:      {0, 63, 64, 127, 128, 191, 192, page - 1},
				}},
				{RuleIndex: 1, Match: match{decision.Destination: {1}, decision.Source: tail}},
				{RuleIndex: 2, Match: match{
					decision.Destination: {0, 1},
					decision.Source:      {1, 62, 65, 129, page - 2},
				}},
				{RuleIndex: 3, Match: match{
					decision.Destination: {2},
					decision.Source:      {page, page + 1, 2*page - 1, 2 * page, sources - 1},
				}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph, err := tc.classes.Compile(tc.rules)
			require.NoError(t, err)
			lanes, err := graph.CompileLanes(nil, math.MaxUint64)
			require.NoError(t, err)
			for destination := range tc.classes[decision.Destination] {
				for source := range tc.classes[decision.Source] {
					key := decision.Classes{decision.Destination: destination, decision.Source: source}
					require.Equal(t, lookup(graph, key), laneLookup(lanes, key), "classes %v", key)
				}
			}
		})
	}
}

// Test_Graph_LaneCodeWidth verifies that the largest local class number
// selects the code width, including the last code that fits in 16 bits.
func Test_Graph_LaneCodeWidth(t *testing.T) {
	const count = 1 << 16
	rules := make([]decision.Alternative, count)
	for idx := range rules {
		rules[idx] = decision.Alternative{RuleIndex: uint32(idx), Match: match{decision.Source: {uint32(idx)}}}
	}
	for _, tc := range []struct {
		name           string
		sources, words uint32
	}{
		{"packed", count, uint32(layout.AclLaneCount) / 2},
		{"wide", count + 1, uint32(layout.AclLaneCount)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			classes := decision.Classes{1, 1, 1, 1, 1, tc.sources}
			graph, err := classes.Compile(rules)
			require.NoError(t, err)
			lanes, err := graph.CompileLanes(nil, math.MaxUint64)
			require.NoError(t, err)
			require.Equal(t, tc.words, lanes.CodeWords)
			for _, idx := range []uint32{0, count - 1, tc.sources - 1} {
				want := idx
				if idx == count {
					want = math.MaxUint32
				}
				require.Equal(t, want, laneLookup(lanes, decision.Classes{decision.Source: idx}))
			}
		})
	}
}

// Test_Graph_LaneBudget verifies that all four tables share one budget.
func Test_Graph_LaneBudget(t *testing.T) {
	classes := decision.Classes{1, 1, 1, 1, 1, 1}
	graph, err := classes.Compile(nil)
	require.NoError(t, err)
	const size = (1 + 1 + layout.AclLaneCount/2 + layout.AclLaneCount) * 4
	_, err = graph.CompileLanes(nil, size-1)
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	lanes, err := graph.CompileLanes(nil, size)
	require.NoError(t, err)
	require.Equal(t, uint32(math.MaxUint32), laneLookup(lanes, decision.Classes{}))
}

// Test_Graph_LaneLocalWidth verifies that more than 65536 distinguishable
// sources still fit in packed codes when no lane needs all distinctions.
func Test_Graph_LaneLocalWidth(t *testing.T) {
	// Each destination tests one bit of the source. Together the rows
	// distinguish every source, including the first one with bit 16 set.
	const sources = 1<<16 + 1
	classes := decision.Classes{1, 1, 1, 1, 17, sources}
	rules := make([]decision.Alternative, classes[decision.Destination])
	for bit := range classes[decision.Destination] {
		var selected []uint32
		for source := range classes[decision.Source] {
			if source&(1<<bit) != 0 {
				selected = append(selected, source)
			}
		}
		rules[bit] = decision.Alternative{RuleIndex: bit, Match: match{decision.Source: selected, decision.Destination: {bit}}}
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	lanes, err := graph.CompileLanes(nil, math.MaxUint64)
	require.NoError(t, err)
	require.Equal(t, uint32(layout.AclLaneCount/2), lanes.CodeWords)
	require.Len(t, lanes.Codes, sources*int(lanes.CodeWords))
	for bit := range classes[decision.Destination] {
		key := decision.Classes{decision.Destination: bit, decision.Source: 1 << bit}
		require.Equal(t, bit, laneLookup(lanes, key))
		key[decision.Source]--
		require.Equal(t, uint32(math.MaxUint32), laneLookup(lanes, key))
	}
}
