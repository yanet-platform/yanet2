//go:build linux && (amd64 || arm64)

package decision_test

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm/internal/decision"
)

type match = [len(decision.Classes{})]decision.ClassSet

// lookup reads each level by its dataplane index, independently of the
// order in which the compiler created the pages.
func lookup(graph decision.Graph, key decision.Classes) uint32 {
	classes := graph.Classes
	const pageSize = uint32(layout.AclGraphPageSize)
	row := key[decision.Device]*classes[decision.Protocol] + key[decision.Protocol]
	root := row*classes[decision.SourcePort] + key[decision.SourcePort]
	destination, source := key[decision.Destination], key[decision.Source]
	offset := graph.Levels[layout.AclGraphRoot][root]
	offset = graph.Levels[layout.AclGraphDstPort][offset+key[decision.DestinationPort]]
	offset = graph.Levels[layout.AclGraphDstHigh][offset+destination/pageSize]
	offset = graph.Levels[layout.AclGraphDstLow][offset+destination%pageSize]
	offset = graph.Levels[layout.AclGraphSrcHigh][offset+source/pageSize]
	return graph.Levels[layout.AclGraphSrcLow][offset+source%pageSize]
}

// firstMatch scans the rules independently of their input order.
func firstMatch(rules []decision.Alternative, key decision.Classes) uint32 {
	winner := uint32(math.MaxUint32)
nextRule:
	for _, rule := range rules {
		for axis, values := range rule.Match {
			if values != nil && !slices.Contains(values, key[axis]) {
				continue nextRule
			}
		}
		winner = min(winner, rule.RuleIndex)
	}
	return winner
}

// Test_Classes_WildcardMinimum verifies that the earlier rule can come
// from either set on the same port, depending on the source address.
func Test_Classes_WildcardMinimum(t *testing.T) {
	classes := decision.Classes{1, 1, 1, 2, 1, 3}
	alternatives := []decision.Alternative{
		{RuleIndex: 7},
		{RuleIndex: 2, Match: match{decision.Source: {0}}},
		{RuleIndex: 3, Match: match{decision.DestinationPort: {1}, decision.Source: {0, 1}}},
	}
	graph, err := classes.Compile(alternatives)
	require.NoError(t, err)

	for port, winners := range [2][3]uint32{{2, 7, 7}, {2, 3, 7}} {
		for source, winner := range winners {
			key := decision.Classes{decision.DestinationPort: uint32(port), decision.Source: uint32(source)}
			require.Equal(t, winner, lookup(graph, key), "classes %v", key)
		}
	}
}

// Test_NewClassSet_Coverage verifies that only full coverage becomes
// a wildcard, even when a group supplies no classes at all.
func Test_NewClassSet_Coverage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []uint32
		want   decision.ClassSet
	}{
		{"empty group matches nothing", nil, decision.ClassSet{}},
		{"partial group keeps its classes", []uint32{1}, decision.ClassSet{1}},
		{"full group matches any value", []uint32{0, 1}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, decision.NewClassSet(tc.values, 2))
		})
	}
}

// Test_Classes_FirstMatch verifies that overlapping rules and misses
// survive page sharing across both address boundaries.
func Test_Classes_FirstMatch(t *testing.T) {
	classes := decision.Classes{2, 3, 2, 2, 257, 513}
	rules := []decision.Alternative{
		{RuleIndex: 1, Match: match{decision.SourcePort: {}}},
		{RuleIndex: 12, Match: match{decision.Device: {1}}},
		{RuleIndex: 5, Match: match{decision.Protocol: {0, 2}, decision.DestinationPort: {1}, decision.Destination: {0, 256}}},
		{RuleIndex: 4, Match: match{
			decision.Device: {1}, decision.SourcePort: {1},
			decision.Destination: {255, 256}, decision.Source: {0, 255, 256, 512},
		}},
		{RuleIndex: 4, Match: match{
			decision.Device: {1}, decision.Protocol: {1},
			decision.Destination: {255, 256}, decision.Source: {0, 255, 256, 512},
		}},
		{RuleIndex: 0, Match: match{decision.Source: {256}}},
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	require.Equal(t, classes, graph.Classes)
	packed, err := graph.Fieldmark()
	require.NoError(t, err)
	for device := range classes[decision.Device] {
		for protocol := range classes[decision.Protocol] {
			for sourcePort := range classes[decision.SourcePort] {
				for destinationPort := range classes[decision.DestinationPort] {
					for _, destination := range []uint32{0, 1, 255, 256} {
						for _, source := range []uint32{0, 1, 255, 256, 257, 511, 512} {
							key := decision.Classes{device, protocol, sourcePort, destinationPort, destination, source}
							require.Equal(t, firstMatch(rules, key), lookup(graph, key), "classes %v", key)
							require.Equal(t, firstMatch(rules, key), fieldmarkLookup(packed, key), "classes %v", key)
						}
					}
				}
			}
		}
	}
}

// Test_Classes_DenseGroups verifies that exclusions can expose another
// dense rule, a sparse override, a wildcard or a miss across page edges.
func Test_Classes_DenseGroups(t *testing.T) {
	classes := decision.Classes{3, 3, 4, 4, 6, 513}
	// The two destination sets share their first element and differ in length.
	destinations := decision.ClassSet{5, 2, 0, 4, 1}
	sources := make(decision.ClassSet, 0, classes[decision.Source])
	for source := range classes[decision.Source] {
		sources = append(sources, classes[decision.Source]-1-source)
	}
	wide := slices.DeleteFunc(slices.Clone(sources), func(source uint32) bool {
		return source == 0 || source == 255 || source == 256 || source == 512
	})
	fields := match{
		decision.Device: {2, 0}, decision.Protocol: {1, 0},
		decision.SourcePort: {3, 0, 1}, decision.DestinationPort: {2, 1, 0},
		decision.Destination: destinations, decision.Source: wide,
	}
	later := fields
	later[decision.Source] = sources[1:]
	override := fields
	override[decision.Source] = decision.ClassSet{0, 256, 300}
	rules := []decision.Alternative{
		{RuleIndex: 12, Match: fields},
		{RuleIndex: 9, Match: later},
		{RuleIndex: 11, Match: match{decision.Destination: destinations[:4]}},
		{RuleIndex: 2, Match: override},
		{RuleIndex: 8, Match: match{decision.Source: sources[1:257]}},
		{RuleIndex: 6, Match: fields},
		{RuleIndex: 0, Match: match{decision.Source: {}}},
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	for _, key := range []decision.Classes{
		{0, 0, 0}, {2, 1, 1}, {2, 1, 3}, {1, 0, 0}, {0, 2, 0}, {0, 0, 2},
	} {
		for port := range classes[decision.DestinationPort] {
			key[decision.DestinationPort] = port
			for destination := range classes[decision.Destination] {
				key[decision.Destination] = destination
				for _, source := range []uint32{0, 1, 254, 255, 256, 257, 300, 511, 512} {
					key[decision.Source] = source
					require.Equal(t, firstMatch(rules, key), lookup(graph, key), "classes %v", key)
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
	rules := []decision.Alternative{
		{RuleIndex: 1, Match: match{decision.Destination: {last}, decision.Source: {last}}},
		{RuleIndex: 2, Match: match{decision.Destination: {0, last}, decision.Source: {0}}},
		{RuleIndex: 3, Match: match{
			decision.DestinationPort: {1}, decision.Destination: {last}, decision.Source: {last - 1},
		}},
		{RuleIndex: 4, Match: match{decision.DestinationPort: {1}, decision.Destination: {last - 1}}},
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	for port := range classes[decision.DestinationPort] {
		for _, destination := range []uint32{0, last - 1, last} {
			for _, source := range []uint32{0, last - 1, last} {
				key := decision.Classes{0, 0, 0, port, destination, source}
				require.Equal(t, firstMatch(rules, key), lookup(graph, key), "classes %v", key)
			}
		}
	}
}

// Test_Classes_Compact verifies that a higher-priority wildcard prevents
// every intermediate page built for other rules from being published.
func Test_Classes_Compact(t *testing.T) {
	classes := decision.Classes{2, 1, 2, 1, 512, 512}
	rules := []decision.Alternative{
		{RuleIndex: 0},
		{RuleIndex: 1, Match: match{decision.SourcePort: {1}, decision.DestinationPort: {0}, decision.Source: {0}}},
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	want := [len(graph.Levels)]int{
		layout.AclGraphRoot:    4,
		layout.AclGraphDstPort: 1,
		layout.AclGraphDstHigh: 2,
		layout.AclGraphDstLow:  int(layout.AclGraphPageSize),
		layout.AclGraphSrcHigh: 2,
		layout.AclGraphSrcLow:  int(layout.AclGraphPageSize),
	}
	for level, size := range want {
		require.Len(t, graph.Levels[level], size)
	}
}

// Test_Classes_CompactBudget verifies that the largest level can reuse
// cache space but must fit alongside the pages it replaces.
func Test_Classes_CompactBudget(t *testing.T) {
	// One port overrides the wildcard winner. The build fits in 16 KiB.
	//
	// Once the caches are released, the 4 KiB port page and its copy
	// fit alongside the address pages in 17 KiB.
	classes := decision.Classes{1, 1, 1, 1024, 1, 1}
	rules := make([]decision.Alternative, 128)
	for idx := range rules {
		rules[idx].RuleIndex = uint32(idx + 1)
	}
	rules[0].Match[decision.DestinationPort] = []uint32{0}
	want, err := classes.Compile(rules)
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		budget uint64
		fits   bool
	}{
		{"reuse cache space and release each original level", 17 << 10, true},
		{"reject the copy without returning a partial graph", 16 << 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := classes.CompileWithBudget(rules, tc.budget)
			if tc.fits {
				require.NoError(t, err)
				require.Equal(t, want, got)
				return
			}
			require.Error(t, err)
			require.Equal(t, decision.Graph{}, got)
		})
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
			rules := []decision.Alternative{
				{RuleIndex: tc.paths, Match: match{decision.Destination: {0}}},
			}
			for port := range tc.paths {
				rules = append(rules, decision.Alternative{
					RuleIndex: port,
					Match: match{
						decision.SourcePort: {port}, decision.DestinationPort: {last},
						decision.Destination: {256}, decision.Source: {256},
					},
				})
			}
			// A different candidate list produces the same winners as port zero.
			rules = append(rules, decision.Alternative{
				RuleIndex: 0,
				Match: match{
					decision.SourcePort: {tc.paths}, decision.DestinationPort: {last},
					decision.Destination: {256}, decision.Source: {256},
				},
			})
			graph, err := classes.Compile(rules)
			require.NoError(t, err)
			root := graph.Levels[layout.AclGraphRoot]
			require.Equal(t, root[0], root[tc.paths])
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
						lookup(graph, key),
						"classes %v", key,
					)
				}
			}
		})
	}
}

// Test_Classes_RetainedColumnBudget verifies that sibling device branches
// can reuse one port buffer but must pay for two distinct buffers.
func Test_Classes_RetainedColumnBudget(t *testing.T) {
	// Each device expands 64 distinct groups of 256 ports into a 64 KiB
	// list. The budget leaves room for one list and the rest of the graph.
	const (
		rulesPerDevice = 64
		portCount      = 256
		budget         = 96 << 10
	)
	classes := decision.Classes{2, 1, 2 * portCount, 2 * portCount, 1, 1}
	ports := make([]uint32, portCount)
	for idx := range ports {
		ports[idx] = uint32(idx)
	}
	for _, tc := range []struct {
		name string
		axes []int
		fits bool
	}{
		{"source ports alone", []int{decision.SourcePort}, true},
		{"destination ports alone", []int{decision.DestinationPort}, true},
		{"devices reuse one buffer", []int{decision.SourcePort, decision.SourcePort}, true},
		{"devices retain both buffers", []int{decision.SourcePort, decision.DestinationPort}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := make([]decision.Alternative, 0, len(tc.axes)*rulesPerDevice)
			for device, axis := range tc.axes {
				fields := match{decision.Device: {uint32(device)}}
				for idx := range rulesPerDevice {
					fields[axis] = slices.Clone(ports)
					fields[axis][portCount-1] += uint32(idx)
					// All alternatives share one winner to isolate the column buffers.
					rules = append(rules, decision.Alternative{Match: fields})
				}
			}
			graph, err := classes.CompileWithBudget(rules, budget)
			if tc.fits {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Equal(t, decision.Graph{}, graph)
		})
	}
}

// Test_Classes_RefusesOversizedLists verifies that distinct groups are
// charged before their column lists would expand to 4 GiB.
func Test_Classes_RefusesOversizedLists(t *testing.T) {
	const count = 65536
	classes := decision.Classes{count, 1, 1, 1, 1, 1}
	devices := make([]uint32, count)
	for idx := range devices {
		devices[idx] = uint32(idx)
	}
	// Half the domain in each of 32,768 groups gives 2^30 word indices.
	rules := make([]decision.Alternative, count/2)
	for idx := range rules {
		rules[idx].Match[decision.Device] = devices[idx : idx+count/2]
	}
	graph, err := classes.Compile(rules)
	require.Error(t, err)
	require.Equal(t, decision.Graph{}, graph)
}

// Test_Classes_SharedColumnBudget verifies that a group paints once
// and that dense groups only need list entries for their exceptions.
func Test_Classes_SharedColumnBudget(t *testing.T) {
	const count = 512
	classes := decision.Classes{1, 1, 1, count, 1, 1}
	ports := make([]uint32, 2*count)
	for idx := range ports {
		ports[idx] = uint32(idx % count)
	}
	for _, tc := range []struct {
		name  string
		group func(int) []uint32
	}{
		{"many rules share half the ports", func(int) []uint32 { return ports[:count/2] }},
		{"each group excludes a different port", func(idx int) []uint32 { return ports[idx : idx+count-1] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := make([]decision.Alternative, 64)
			for idx := range rules {
				rules[idx] = decision.Alternative{
					RuleIndex: uint32(idx),
					Match:     match{decision.DestinationPort: tc.group(idx)},
				}
			}
			// Expanding even half the ports for each rule would use 64 KiB alone.
			graph, err := classes.CompileWithBudget(rules, 64<<10)
			require.NoError(t, err)
			for port := range classes[decision.DestinationPort] {
				key := decision.Classes{decision.DestinationPort: port}
				require.Equal(t, firstMatch(rules, key), lookup(graph, key), "port %d", port)
			}
		})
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
