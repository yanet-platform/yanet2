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

// Test_Classes_RefusesInvalidDimensions verifies that an invalid size
// fails before allocating the root and returns no partial image.
func Test_Classes_RefusesInvalidDimensions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		classes decision.Classes
	}{
		{"empty protocol axis", decision.Classes{1, 0, 1, 1, 1, 1}},
		{"destination exceeds two bytes", decision.Classes{1, 1, 1, 1, 65537, 1}},
		{"root exceeds the build limit", decision.Classes{65536, 65536, 65536, 1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph, err := tc.classes.Compile(nil)
			require.Error(t, err)
			require.Equal(t, decision.Graph{}, graph)
		})
	}
}
