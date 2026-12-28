//go:build linux && (amd64 || arm64)

package decision_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm/internal/decision"
)

// Test_Graph_SourceOverlay verifies every source and destination against
// the original pages, including misses, a constant row and shared ranks.
func Test_Graph_SourceOverlay(t *testing.T) {
	const hosts = 257
	classes := decision.Classes{1, 1, 1, 1, hosts + 2, hosts + 1}
	var rules []decision.Alternative
	for idx := range uint32(hosts) {
		rules = append(rules, decision.Alternative{
			RuleIndex: idx, Match: match{decision.Source: {idx}, decision.Destination: {idx}},
		})
	}
	rules = append(rules, decision.Alternative{RuleIndex: hosts, Match: match{decision.Destination: {hosts}}})
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	marked, err := graph.Fieldmark()
	require.NoError(t, err)
	runs := &classify.Net6Runs{Upper: []classify.Net6Run{{}}}
	packed, err := marked.WithNet6(runs, runs)
	require.NoError(t, err)
	width := packed.SourceRankBits
	require.NotZero(t, width)
	const lanes = uint32(layout.AclSourceLanes)
	cells := packed.Levels[layout.AclGraphDstLow]
	ranks := packed.Levels[layout.AclGraphSrcHigh]
	table := packed.Levels[layout.AclGraphSrcLow]
	// A single port row gives each destination exactly one cell.
	for dst := range classes[decision.Destination] {
		edge, background := cells[2*dst], cells[2*dst+1]
		for src := range classes[decision.Source] {
			got := background
			if edge != math.MaxUint32 {
				lane := edge % lanes
				word := ranks[(src*lanes+lane)/2]
				rank := word >> (16 * (lane % 2)) & math.MaxUint16
				slot := table[edge/lanes+rank]
				if slot&(1<<width-1) == rank+1 {
					got = slot>>width - 1
				}
			}
			key := decision.Classes{decision.Destination: dst, decision.Source: src}
			require.Equal(t, lookup(graph, key), got, "classes %v", key)
		}
	}
}

// Test_Graph_WideException verifies that large rule indices keep the
// original page format instead of being truncated to fit a tagged slot.
func Test_Graph_WideException(t *testing.T) {
	const hosts = 128
	classes := decision.Classes{1, 1, 1, 1, hosts, hosts}
	var rules []decision.Alternative
	for idx := range uint32(hosts) {
		rules = append(rules, decision.Alternative{
			RuleIndex: math.MaxUint32 - 1 - idx, Match: match{decision.Source: {idx}, decision.Destination: {idx}},
		})
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	marked, err := graph.Fieldmark()
	require.NoError(t, err)
	runs := &classify.Net6Runs{Upper: []classify.Net6Run{{}}}
	packed, err := marked.WithNet6(runs, runs)
	require.NoError(t, err)
	require.Zero(t, packed.SourceRankBits)
	require.Contains(t, packed.Levels[layout.AclGraphSrcLow], uint32(math.MaxUint32-1))
}
