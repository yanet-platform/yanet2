package l3bpb_test

import (
	"github.com/stretchr/testify/require"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"testing"
)

// Test_PolicyBinding_CanonicalContent verifies that host bits do not affect
// encoding, but action order and a repeated source prefix do.
func Test_PolicyBinding_CanonicalContent(t *testing.T) {
	n := &commonpb.IPv4Network{Addr: &commonpb.IPv4Address{Addr: 0xc0000201}, Mask: &commonpb.IPv4Address{Addr: 0xffffff00}}
	v := &commonpb.IPv6Network{Addr: &commonpb.IPv6Address{Hi: 1, Lo: 7}, Mask: &commonpb.IPv6Address{Hi: 0xffffffffffffffff, Lo: 0xffff000000000000}}
	r := &aclpb.Rule{Counter: "c", Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_COUNT}, {}}, Sources4: []*commonpb.IPv4Network{n}, Destinations4: []*commonpb.IPv4Network{n}, Sources6: []*commonpb.IPv6Network{v}, Destinations6: []*commonpb.IPv6Network{v}}
	p := &pb.PolicyBinding{Source: []byte("s"), Key: []byte("k"), Revision: []byte("v"), Policy: &pb.PolicyBinding_Rules{Rules: &pb.NativeRules{Rules: []*aclpb.Rule{r}}}}
	canon := func() []byte { b, e := p.CanonicalContent(); require.NoError(t, e); return b }
	first := canon()
	n.Addr.Addr++
	v.Addr.Lo++
	require.Equal(t, first, canon())
	r.Actions[0], r.Actions[1] = r.Actions[1], r.Actions[0]
	second := canon()
	require.NotEqual(t, first, second)
	r.Sources4 = append(r.Sources4, proto.CloneOf(n))
	require.NotEqual(t, second, canon())
	r.Counter = ""
	_, err := p.CanonicalContent()
	require.Error(t, err)
	p.Policy = &pb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}}
	empty := canon()
	require.NotEqual(t, first, empty)
	p.GetDenyAll().ProtoReflect().SetUnknown([]byte{8, 1})
	_, err = p.CanonicalContent()
	require.Error(t, err)
}
