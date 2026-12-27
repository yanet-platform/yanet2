package routemplsfb_test

import (
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
)

// Test_CreateConfigRequest_Validate verifies that required fields and
// native label and counter bounds retain the offending rule index.
func Test_CreateConfigRequest_Validate(t *testing.T) {
	prefix := &commonfb.IPPrefixT{}
	for _, tc := range []struct {
		name    string
		prefix  *commonfb.IPPrefixT
		path    *routemplsfb.NextHopT
		message string
	}{
		{"missing prefix", nil, &routemplsfb.NextHopT{}, "prefix is required"},
		{"missing next hop", prefix, nil, "nexthop is required"},
		{"zero label", prefix, &routemplsfb.NextHopT{}, ""},
		{"maximum label", prefix, &routemplsfb.NextHopT{Label: 1048575}, ""},
		{"label exceeds 20 bits", prefix, &routemplsfb.NextHopT{Label: 1048576}, "nexthop: label 1048576 must be in range 0..1048575"},
		{"embedded NUL", prefix, &routemplsfb.NextHopT{Counter: "a\x00b"}, "nexthop: counter must not contain NUL"},
		{"counter lacks space for terminator", prefix, &routemplsfb.NextHopT{
			Counter: strings.Repeat("x", commonfb.MaxCounterNameLen),
		}, "nexthop: counter must be shorter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			request := routemplsfb.CreateConfigRequestT{Name: "mpls0", Rules: []*routemplsfb.RuleT{
				{Prefix: prefix, Nexthop: &routemplsfb.NextHopT{}},
				{Prefix: tc.prefix, Nexthop: tc.path},
			}}
			builder.Finish(request.Pack(builder))
			err := routemplsfb.GetRootAsCreateConfigRequest(builder.FinishedBytes(), 0).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "rules[1]: "+tc.message)
			}
		})
	}
}

// Test_Requests_RequireName verifies that only listing can omit a name.
func Test_Requests_RequireName(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routemplsfb.CreateConfigRequestT{}).Pack(builder))
	require.ErrorContains(t, routemplsfb.GetRootAsCreateConfigRequest(builder.FinishedBytes(), 0).Validate(), "name is required")
	builder.Reset()
	builder.Finish((&routemplsfb.ShowConfigRequestT{}).Pack(builder))
	require.ErrorContains(t, routemplsfb.GetRootAsShowConfigRequest(builder.FinishedBytes(), 0).Validate(), "name is required")
	builder.Reset()
	builder.Finish((&routemplsfb.DeleteConfigRequestT{}).Pack(builder))
	require.ErrorContains(t, routemplsfb.GetRootAsDeleteConfigRequest(builder.FinishedBytes(), 0).Validate(), "name is required")
}

// Test_ShowConfigRequest_Validate verifies that the address family filters
// are mutually exclusive.
func Test_ShowConfigRequest_Validate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ipv4, ipv6 bool
	}{
		{"both families", false, false},
		{"IPv4 only", true, false},
		{"IPv6 only", false, true},
		{"conflicting filters", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			request := routemplsfb.ShowConfigRequestT{Name: "mpls0", Ipv4Only: tc.ipv4, Ipv6Only: tc.ipv6}
			builder.Finish(request.Pack(builder))
			err := routemplsfb.GetRootAsShowConfigRequest(builder.FinishedBytes(), 0).Validate()
			if tc.ipv4 && tc.ipv6 {
				require.ErrorContains(t, err, "ipv4_only and ipv6_only")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
