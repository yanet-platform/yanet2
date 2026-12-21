//go:build linux && (amd64 || arm64)

package aclshm_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

func mustContiguous4(s string) xnetip.Contiguous[xnetip.Network4] {
	return xnetip.MustParseContiguous4(s)
}

// TestExpandRuleKind pins the kind contract: the absent conditions
// inside the declared kind spell out as the explicit wildcards, and a
// condition authored outside the kind is an error.
func TestExpandRuleKind(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rule    aclshm.ACLRule
		want    aclshm.ACLRule
		wantErr string
	}{
		{
			name: "unspecified travels as authored",
			rule: aclshm.ACLRule{Src4s: []xnetip.Contiguous[xnetip.Network4]{
				mustContiguous4("10.0.0.0/8"),
			}},
			want: aclshm.ACLRule{Src4s: []xnetip.Contiguous[xnetip.Network4]{
				mustContiguous4("10.0.0.0/8"),
			}},
		},
		{
			name: "l2 carries every condition absent",
			rule: aclshm.ACLRule{Kind: aclshm.RuleKindL2},
			want: aclshm.ACLRule{Kind: aclshm.RuleKindL2},
		},
		{
			name: "l2 rejects networks",
			rule: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL2,
				Src4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			},
			wantErr: "no network, protocol or port condition",
		},
		{
			name: "l2 rejects ports",
			rule: aclshm.ACLRule{
				Kind:          aclshm.RuleKindL2,
				SrcPortRanges: anyPorts,
			},
			wantErr: "no network, protocol or port condition",
		},
		{
			name: "l2 rejects a fragment condition",
			rule: aclshm.ACLRule{
				Kind:     aclshm.RuleKindL2,
				Fragment: filter.FragmentFrag,
			},
			wantErr: "fragment condition of an l2 rule",
		},
		{
			name: "l3 fills the partner side and the protocol wildcard",
			rule: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL3,
				Src4s: []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
			},
			want: aclshm.ACLRule{
				Kind:          aclshm.RuleKindL3,
				Src4s:         []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				SrcPortRanges: anyPorts,
				DstPortRanges: anyPorts,
				ProtoRanges: filter.ProtoRanges{
					{From: 0, To: 0xffff},
				},
			},
		},
		{
			name: "l3 fills the v6 partner side alone",
			rule: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL3,
				Dst6s: []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2a02::/32")},
			},
			want: aclshm.ACLRule{
				Kind:          aclshm.RuleKindL3,
				Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
				Dst6s:         []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2a02::/32")},
				SrcPortRanges: anyPorts,
				DstPortRanges: anyPorts,
				ProtoRanges: filter.ProtoRanges{
					{From: 0, To: 0xffff},
				},
			},
		},
		{
			name: "l3 keeps the authored protocol range",
			rule: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL3,
				Src4s: []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				ProtoRanges: filter.ProtoRanges{
					{From: 6 << 8, To: 6<<8 | 0xff},
				},
			},
			want: aclshm.ACLRule{
				Kind:          aclshm.RuleKindL3,
				Src4s:         []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				SrcPortRanges: anyPorts,
				DstPortRanges: anyPorts,
				ProtoRanges: filter.ProtoRanges{
					{From: 6 << 8, To: 6<<8 | 0xff},
				},
			},
		},
		{
			name: "l3 keeps the exported whole byte split of a typed transport",
			rule: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL3,
				Src4s: []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				ProtoRanges: filter.ProtoRanges{
					{From: 6 << 8, To: 6<<8 | 0x7f},
					{From: 6<<8 | 0x80, To: 6<<8 | 0xff},
				},
			},
			want: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL3,
				Src4s: []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				ProtoRanges: filter.ProtoRanges{
					{From: 6 << 8, To: 6<<8 | 0x7f},
					{From: 6<<8 | 0x80, To: 6<<8 | 0xff},
				},
				SrcPortRanges: anyPorts,
				DstPortRanges: anyPorts,
			},
		},
		{
			name: "l3 keeps the exported zero subtype pin of udp",
			rule: aclshm.ACLRule{
				Kind:        aclshm.RuleKindL3,
				Src4s:       []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				ProtoRanges: filter.ProtoRanges{{From: 17 << 8, To: 17 << 8}},
			},
			want: aclshm.ACLRule{
				Kind:          aclshm.RuleKindL3,
				Src4s:         []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				ProtoRanges:   filter.ProtoRanges{{From: 17 << 8, To: 17 << 8}},
				SrcPortRanges: anyPorts,
				DstPortRanges: anyPorts,
			},
		},
		{
			name: "l3 rejects a zero subtype pin of a byte protocol",
			rule: aclshm.ACLRule{
				Kind:        aclshm.RuleKindL3,
				Src4s:       []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				ProtoRanges: filter.ProtoRanges{{From: 6 << 8, To: 6 << 8}},
			},
			wantErr: "no transport byte condition",
		},
		{
			name: "l3 rejects a half span without its partner",
			rule: aclshm.ACLRule{
				Kind:        aclshm.RuleKindL3,
				Src4s:       []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				ProtoRanges: filter.ProtoRanges{{From: 6 << 8, To: 6<<8 | 0x7f}},
			},
			wantErr: "no transport byte condition",
		},
		{
			name: "l3 rejects ports",
			rule: aclshm.ACLRule{
				Kind:          aclshm.RuleKindL3,
				Src4s:         []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				SrcPortRanges: anyPorts,
			},
			wantErr: "no port condition",
		},
		{
			name: "l3 rejects a transport byte condition",
			rule: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL3,
				Src4s: []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				ProtoRanges: filter.ProtoRanges{
					{From: 6 << 8, To: 6<<8 | 0x3f},
				},
			},
			wantErr: "no transport byte condition",
		},
		{
			name:    "l3 without a network side is an error",
			rule:    aclshm.ACLRule{Kind: aclshm.RuleKindL3},
			wantErr: "names no network side",
		},
		{
			name: "l4 fills the absent port sides",
			rule: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL4,
				Src4s: []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				ProtoRanges: filter.ProtoRanges{
					{From: 17 << 8, To: 17<<8 | 0xff},
				},
				DstPortRanges: filter.PortRanges{{From: 53, To: 53}},
			},
			want: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL4,
				Src4s: []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				ProtoRanges: filter.ProtoRanges{
					{From: 17 << 8, To: 17<<8 | 0xff},
				},
				SrcPortRanges: anyPorts,
				DstPortRanges: filter.PortRanges{{From: 53, To: 53}},
			},
		},
		{
			name: "l4 keeps the transport byte condition",
			rule: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL4,
				Src4s: []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				ProtoRanges: filter.ProtoRanges{
					{From: 6 << 8, To: 6<<8 | 0x3f},
				},
			},
			want: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL4,
				Src4s: []xnetip.Contiguous[xnetip.Network4]{mustContiguous4("10.0.0.0/8")},
				Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				ProtoRanges: filter.ProtoRanges{
					{From: 6 << 8, To: 6<<8 | 0x3f},
				},
				SrcPortRanges: anyPorts,
				DstPortRanges: anyPorts,
			},
		},
		{
			name:    "unknown kind is an error",
			rule:    aclshm.ACLRule{Kind: aclshm.RuleKind(99)},
			wantErr: "unknown rule kind",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := aclshm.ExpandRuleKind(&tc.rule)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, tc.rule)
		})
	}
}
