//go:build linux && (amd64 || arm64)

package decision_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm/internal/decision"
)

// fieldmarkLookup extracts the source row from a packed port and destination.
func fieldmarkLookup(graph decision.Graph, key decision.Classes) uint32 {
	classes := graph.Classes
	row := key[decision.Device]*classes[decision.Protocol] + key[decision.Protocol]
	root := row*classes[decision.SourcePort] + key[decision.SourcePort]
	port := graph.Levels[layout.AclGraphRoot][root] + key[decision.DestinationPort]
	read := func(words []uint32, idx uint32) uint64 {
		return uint64(words[2*idx]) | uint64(words[2*idx+1])<<32
	}
	tag := read(graph.Levels[layout.AclGraphDstHigh], key[decision.Destination])
	shift, width := uint32(tag&127), uint32(tag>>7&63)
	word := read(graph.Levels[layout.AclGraphDstPort], 2*port+shift/64)
	rank := (word >> (shift % 64)) & (1<<width - 1)
	offset := graph.Levels[layout.AclGraphDstLow][tag>>13+rank]
	source := key[decision.Source]
	const pageSize = uint32(layout.AclGraphPageSize)
	page := graph.Levels[layout.AclGraphSrcHigh][offset+source/pageSize]
	return graph.Levels[layout.AclGraphSrcLow][page+source%pageSize]
}

// Test_Graph_Fieldmark verifies that independent destination groups can
// share a mark across both words and leave a constant column unmarked.
func Test_Graph_Fieldmark(t *testing.T) {
	const groups = 40
	classes := decision.Classes{1, 1, 1, 32, groups*16 + 1, 1}
	var rules []decision.Alternative
	for group := range uint32(groups) {
		for rank := uint32(1); rank < 8; rank++ {
			var ports decision.ClassSet
			for port := range classes[decision.DestinationPort] {
				if port>>(group%3)&7 == rank {
					ports = append(ports, port)
				}
			}
			rules = append(rules, decision.Alternative{
				RuleIndex: group*8 + rank,
				Match:     match{decision.DestinationPort: ports, decision.Destination: {group * 16}},
			})
		}
	}
	graph, err := classes.Compile(rules)
	require.NoError(t, err)
	packed, err := graph.Fieldmark()
	require.NoError(t, err)
	require.Len(t, packed.Levels[layout.AclGraphDstLow], groups*16*8+1)
	for port := range classes[decision.DestinationPort] {
		for destination := range classes[decision.Destination] {
			key := decision.Classes{decision.DestinationPort: port, decision.Destination: destination}
			require.Equal(t, lookup(graph, key), fieldmarkLookup(packed, key), "classes %v", key)
		}
	}
}
