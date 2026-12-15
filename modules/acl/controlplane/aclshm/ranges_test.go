package aclshm_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

var wholePorts = filter.PortRanges{{From: 0, To: 65535}}

// tcpSyn and greWhole spell the mixed alternatives of one rule: TCP
// restricted to its SYN flag byte, GRE left whole.
var (
	tcpSyn   = filter.NewProtoRange(6, filter.ExactSubtype(0x02))
	greWhole = filter.NewProtoRange(47, filter.AnySubtype())
)

// TestSplitProtoRanges pins the byte split of the authored 16 bit
// protocol ranges: the high byte spans for the shared core, the low
// byte sub-spans clamped at the protocol edges for the transport
// leaves.
func TestSplitProtoRanges(t *testing.T) {
	split := aclshm.SplitProtoRanges(filter.ProtoRanges{
		// Protos 1..3 with whole transport bytes.
		{From: 1 << 8, To: 3<<8 | 0xff},
		// TCP only, flags 0..0x3f.
		{From: 6 << 8, To: 6<<8 | 0x3f},
		// Protos 6..17: clamps to the whole byte at both single
		// protocol edges outside the span.
		{From: 6<<8 | 0x40, To: 17<<8 | 0x7f},
		// ICMPv6 only, types 0x80..0xff.
		{From: 58<<8 | 0x80, To: 58<<8 | 0xff},
	})

	assert.Equal(t, []aclshm.LineRange{
		{From: 1, To: 3},
		{From: 6, To: 6},
		{From: 6, To: 17},
		{From: 58, To: 58},
	}, split.IpProto)

	assert.Equal(t, []aclshm.LineRange{
		{From: 0, To: 0x3f},
		{From: 0x40, To: 0xff},
	}, split.TCPFlags)

	assert.Equal(t, []aclshm.LineRange{
		{From: 0, To: 0xff},
		{From: 0x80, To: 0xff},
	}, split.ICMPTypes)

	// The plain ranges stay in the authored 16 bit encoding: the
	// protos 1..3 span is whole at both edges, the 6..17 span trims
	// both constrained edge protocols down to 7..16, and the two
	// single protocol spans with a constrained low edge keep none.
	assert.Equal(t, filter.ProtoRanges{
		{From: 1 << 8, To: 3<<8 | 0xff},
		{From: 7 << 8, To: 16<<8 | 0xff},
	}, split.Plain)

	assert.False(t, split.WholeL4)
}

// TestRulePathMembership pins the family path routing of one rule:
// the plain path takes the whole byte alternatives of a rule with
// whole ports and the fragment constrained ones, and every protocol
// path takes the rules that can match a packet of its protocol and
// are not fully owned by the plain path.
func TestRulePathMembership(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protos   filter.ProtoRanges
		srcPorts filter.PortRanges
		fragment filter.Fragment
		want     aclshm.PathFlags
	}{
		{
			name:     "whole_byte_full_ports_is_plain",
			protos:   filter.ProtoRanges{{From: 0, To: 0xffff}},
			srcPorts: wholePorts,
			want:     aclshm.PathFlags{Plain: true},
		},
		{
			// An empty authored set matches nothing: no derived
			// interval is whole, so the rule resolves through no
			// path. The wildcard is the explicit whole encoded range
			// of the case above.
			name:     "no_proto_ranges_matches_nothing",
			protos:   filter.ProtoRanges{},
			srcPorts: wholePorts,
			want:     aclshm.PathFlags{},
		},
		{
			// A port restriction keeps the wildcard rule off the
			// plain path and no protocol path covers it either: the
			// packets without ports never match it.
			name:     "no_proto_ranges_partial_ports_matches_nothing",
			protos:   filter.ProtoRanges{},
			srcPorts: filter.PortRanges{{From: 100, To: 200}},
			want:     aclshm.PathFlags{},
		},
		{
			name:     "whole_byte_partial_ports_is_tcp",
			protos:   filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype())},
			srcPorts: filter.PortRanges{{From: 100, To: 200}},
			want:     aclshm.PathFlags{TCP: true},
		},
		{
			name:   "udp_zero_subtype_partial_span_is_udp",
			protos: filter.ProtoRanges{{From: 17 << 8, To: 17<<8 | 0x7f}},
			want:   aclshm.PathFlags{UDP: true},
		},
		{
			name:   "udp_subtype_without_zero_matches_nothing",
			protos: filter.ProtoRanges{{From: 17<<8 | 0x40, To: 17<<8 | 0x7f}},
			want:   aclshm.PathFlags{},
		},
		{
			name:     "mixed_udp_zero_and_tcp_whole_keeps_plain",
			srcPorts: wholePorts,
			protos: filter.ProtoRanges{
				{From: 17 << 8, To: 17 << 8},
				filter.NewProtoRange(6, filter.AnySubtype()),
			},
			want: aclshm.PathFlags{
				Plain: true, TCP: true, UDP: true,
			},
		},
		{
			name:     "icmp_partial_ports_stays_out",
			protos:   filter.ProtoRanges{filter.NewProtoRange(1, filter.ExactSubtype(8))},
			srcPorts: filter.PortRanges{{From: 100, To: 200}},
			want:     aclshm.PathFlags{},
		},
		{
			name:     "icmp_whole_span_whole_byte_is_plain",
			srcPorts: wholePorts,
			protos:   filter.ProtoRanges{{From: 1 << 8, To: 58<<8 | 0xff}},
			want:     aclshm.PathFlags{Plain: true},
		},
		{
			name:     "icmp_partial_type_span_is_icmp",
			srcPorts: wholePorts,
			protos:   filter.ProtoRanges{{From: 1 << 8, To: 1<<8 | 0x7f}},
			want:     aclshm.PathFlags{ICMP: true},
		},
		{
			name:     "mixed_whole_icmp_and_partial_udp_keeps_plain",
			srcPorts: wholePorts,
			protos: filter.ProtoRanges{
				{From: 1 << 8, To: 1<<8 | 0xff},
				{From: 17 << 8, To: 17<<8 | 0x7f},
			},
			want: aclshm.PathFlags{
				Plain: true, UDP: true, ICMP: true,
			},
		},
		{
			// A transport byte restriction keeps its protocols out
			// of the plain path alone: the whole byte GRE
			// alternative of the same rule keeps matching the
			// packets without the byte through the plain ranges.
			name:     "mixed_tcp_syn_and_gre_is_plain_and_tcp",
			srcPorts: wholePorts,
			protos: filter.ProtoRanges{
				tcpSyn,
				greWhole,
			},
			want: aclshm.PathFlags{Plain: true, TCP: true},
		},
		{
			name:     "mixed_tcp_syn_and_tcp_whole_is_plain_and_tcp",
			srcPorts: wholePorts,
			protos: filter.ProtoRanges{
				tcpSyn,
				filter.NewProtoRange(6, filter.AnySubtype()),
			},
			want: aclshm.PathFlags{Plain: true, TCP: true},
		},
		{
			name:     "mixed_icmp_type_and_gre_is_plain_and_icmp",
			srcPorts: wholePorts,
			protos: filter.ProtoRanges{
				filter.NewProtoRange(1, filter.ExactSubtype(8)),
				greWhole,
			},
			want: aclshm.PathFlags{Plain: true, ICMP: true},
		},
		{
			// A port restriction keeps the packets without ports
			// out of the whole rule: the plain path has no port
			// leaf, so only the tcp path of the rule survives it.
			name: "mixed_tcp_syn_and_gre_partial_ports_is_tcp",
			protos: filter.ProtoRanges{
				tcpSyn,
				greWhole,
			},
			srcPorts: filter.PortRanges{{From: 100, To: 200}},
			want:     aclshm.PathFlags{TCP: true},
		},
		{
			name:     "fragment_constrained_whole_byte_is_plain",
			protos:   filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype())},
			fragment: filter.FragmentFrag,
			want:     aclshm.PathFlags{Plain: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := aclshm.RulePathMembership(
				tc.protos, tc.srcPorts, wholePorts, tc.fragment,
			)
			assert.Equal(t, tc.want, got)
		})
	}
}
