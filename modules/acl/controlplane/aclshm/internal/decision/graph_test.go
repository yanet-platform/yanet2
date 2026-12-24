package decision_test

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm/internal/decision"
)

// lookup follows the six offsets for a tuple of leaf classes.
func lookup(graph decision.Graph, classes, key decision.Classes) uint32 {
	row := key[decision.Device]*classes[decision.Protocol] + key[decision.Protocol]
	destination, source := key[decision.Destination], key[decision.Source]
	path := [...]uint32{
		row*classes[decision.SourcePort] + key[decision.SourcePort],
		key[decision.DestinationPort],
		destination >> 8, destination & 255,
		source >> 8, source & 255,
	}
	var offset uint32
	for level, value := range path {
		offset = graph[level][offset+value]
	}
	return offset
}

// firstMatch scans the rules independently of their input order.
func firstMatch(rules []decision.Rule, key decision.Classes) uint32 {
	winner := uint32(math.MaxUint32)
nextRule:
	for _, rule := range rules {
		for axis, values := range rule.Match {
			if values != nil && !slices.Contains(values, key[axis]) {
				continue nextRule
			}
		}
		winner = min(winner, rule.Index)
	}
	return winner
}

// Test_Classes_FirstMatch verifies that overlapping rules and misses
// survive page sharing across both address boundaries.
func Test_Classes_FirstMatch(t *testing.T) {
	classes := decision.Classes{2, 3, 2, 2, 257, 513}
	rules := []decision.Rule{
		{Index: 1, Match: [6][]uint32{nil, nil, {}, nil, nil, nil}},
		{Index: 12, Match: [6][]uint32{{1}, nil, nil, nil, nil, nil}},
		{Index: 5, Match: [6][]uint32{nil, {0, 2}, nil, {1}, {0, 256}, nil}},
		{Index: 4, Match: [6][]uint32{{1}, nil, {1}, nil, {255, 256}, {0, 255, 256, 512}}},
		{Index: 4, Match: [6][]uint32{{1}, {1}, nil, nil, {255, 256}, {0, 255, 256, 512}}},
		{Index: 0, Match: [6][]uint32{nil, nil, nil, nil, nil, {256}}},
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	for device := range classes[decision.Device] {
		for protocol := range classes[decision.Protocol] {
			for sourcePort := range classes[decision.SourcePort] {
				for destinationPort := range classes[decision.DestinationPort] {
					for _, destination := range []uint32{0, 1, 255, 256} {
						for _, source := range []uint32{0, 1, 255, 256, 257, 511, 512} {
							key := decision.Classes{device, protocol, sourcePort, destinationPort, destination, source}
							require.Equal(t, firstMatch(rules, key), lookup(graph, classes, key), "classes %v", key)
						}
					}
				}
			}
		}
	}
}

// Test_Classes_WideAddresses verifies that a wildcard merged with a port
// exception preserves the upper address bits at both levels of the merge.
func Test_Classes_WideAddresses(t *testing.T) {
	const last = 1 << 16
	classes := decision.Classes{1, 1, 1, 2, last + 1, last + 1}
	rules := []decision.Rule{
		{Index: 1, Match: [6][]uint32{decision.Destination: {last}, decision.Source: {last}}},
		{Index: 2, Match: [6][]uint32{decision.Destination: {0, last}, decision.Source: {0}}},
		{Index: 3, Match: [6][]uint32{decision.DestinationPort: {1}, decision.Destination: {last}, decision.Source: {last - 1}}},
		{Index: 4, Match: [6][]uint32{decision.DestinationPort: {1}, decision.Destination: {last - 1}}},
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	for port := range classes[decision.DestinationPort] {
		for _, destination := range []uint32{0, last - 1, last} {
			for _, source := range []uint32{0, last - 1, last} {
				key := decision.Classes{0, 0, 0, port, destination, source}
				require.Equal(t, firstMatch(rules, key), lookup(graph, classes, key), "classes %v", key)
			}
		}
	}
}

// Test_Classes_Compact verifies that a higher-priority wildcard prevents
// every intermediate page built for other rules from being published.
func Test_Classes_Compact(t *testing.T) {
	classes := decision.Classes{2, 1, 2, 1, 512, 512}
	rules := []decision.Rule{
		{Index: 0},
		{Index: 1, Match: [6][]uint32{nil, nil, {1}, {0}, nil, {0}}},
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	for level, size := range []int{4, 1, 2, 256, 2, 256} {
		require.Len(t, graph[level], size)
	}
}

// Test_Classes_PageSharing verifies that a page built again after many
// distinct siblings still shares its original offset and rule decisions.
func Test_Classes_PageSharing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ports uint32
		paths uint32
	}{
		{name: "page width does not divide the block size", ports: 257, paths: 130},
		{name: "one page wider than a block", ports: 65536, paths: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			classes := decision.Classes{1, 1, tc.paths + 2, tc.ports, 257, 257}
			last := tc.ports - 1
			rules := []decision.Rule{
				{Index: tc.paths, Match: [6][]uint32{decision.Destination: {0}}},
			}
			for port := range tc.paths {
				rules = append(rules, decision.Rule{
					Index: port,
					Match: [6][]uint32{nil, nil, {port}, {last}, {256}, {256}},
				})
			}
			// A different candidate list produces the same winners as port zero.
			rules = append(rules, decision.Rule{
				Index: 0,
				Match: [6][]uint32{nil, nil, {tc.paths}, {last}, {256}, {256}},
			})
			graph, err := classes.Compile(rules)
			require.NoError(t, err)
			require.Equal(t, graph[0][0], graph[0][tc.paths])
			for port := range classes[decision.SourcePort] {
				for _, key := range []decision.Classes{
					{0, 0, port, last, 256, 256},
					{0, 0, port, 0, 256, 256},
					{0, 0, port, last, 0, 256},
					{0, 0, port, last, 256, 0},
				} {
					require.Equal(
						t,
						firstMatch(rules, key),
						lookup(graph, classes, key),
						"classes %v", key,
					)
				}
			}
		})
	}
}

// Test_Classes_RefusesOversizedLists verifies that repeated references
// to a wide class set count toward the budget before expansion.
func Test_Classes_RefusesOversizedLists(t *testing.T) {
	classes := decision.Classes{65536, 1, 1, 1, 1, 1}
	devices := make([]uint32, classes[decision.Device])
	for idx := range devices {
		devices[idx] = uint32(idx)
	}
	rules := make([]decision.Rule, 4096)
	for idx := range rules {
		rules[idx].Match[decision.Device] = devices
	}
	graph, err := classes.Compile(rules)
	require.Error(t, err)
	require.Equal(t, decision.Graph{}, graph)
}

// Test_Classes_RefusesInvalidDimensions verifies that an invalid size
// fails before allocating the root and returns no partial image.
func Test_Classes_RefusesInvalidDimensions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		classes decision.Classes
	}{
		{"empty protocol axis", decision.Classes{1, 0, 1, 1, 1, 1}},
		{"destination port exceeds its domain", decision.Classes{1, 1, 1, 65537, 1, 1}},
		{"destination workspace exceeds the build limit", decision.Classes{1, 1, 1, 1, math.MaxUint32, 1}},
		{"source workspace exceeds the build limit", decision.Classes{1, 1, 1, 1, 1, math.MaxUint32}},
		{"root exceeds the build limit", decision.Classes{65536, 65536, 65536, 1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph, err := tc.classes.Compile(nil)
			require.Error(t, err)
			require.Equal(t, decision.Graph{}, graph)
		})
	}
}
