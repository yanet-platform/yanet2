package aclsnapshot_test

import (
	"bytes"
	"errors"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
)

// snapshotRules covers the three layers and both families in publication order.
func snapshotRules() []aclshm.ACLRule {
	return []aclshm.ACLRule{
		{
			Kind:    aclshm.RuleKindL4,
			Devices: filter.Devices{{Name: "port0"}, {Name: "port1"}},
			Counter: "clients",
			Actions: []aclshm.ACLAction{
				{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionCheckState},
				{Kind: aclshm.ActionCreateState}, {Kind: aclshm.ActionAllow},
			},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/24")},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1:0:abcd::/ffff:ffff:ffff:0:ffff::")},
			Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			SrcPortRanges: filter.PortRanges{{From: 1, To: 65535}},
			DstPortRanges: filter.PortRanges{{From: 80, To: 80}, {From: 443, To: 443}},
			Transports: []aclshm.Transport{
				{Protocol: aclshm.TransportTCP, TCPFlags: aclshm.TCPFlags{Mask: 0x12, Value: 0x02}},
				{Protocol: aclshm.TransportUDP},
				{Protocol: aclshm.TransportICMPv4},
				{Protocol: aclshm.TransportICMPv6, ICMPTypes: []uint32{}},
				{Protocol: aclshm.TransportICMPv6, ICMPTypes: []uint32{128, 129}},
			},
		},
		{
			Kind: aclshm.RuleKindL3, ProtoRanges: filter.ProtoRanges{{From: 47, To: 50}},
			Fragment: filter.FragmentFrag, Actions: []aclshm.ACLAction{{Kind: aclshm.ActionDeny}},
		},
		{Kind: aclshm.RuleKindL2, Actions: []aclshm.ACLAction{{Kind: aclshm.ActionLog}}},
	}
}

// buildSnapshot gives each configuration its own builder and both map links.
func buildSnapshot(t *testing.T, rules []aclshm.ACLRule) *aclsnapshot.Snapshot {
	t.Helper()
	snapshot, err := aclsnapshot.Build(flatbuffers.NewBuilder(0), "edge", rules, "state4", "state6")
	require.NoError(t, err)
	return snapshot
}

// wireBytes borrows the single immutable slice returned by the sending codec.
func wireBytes(t *testing.T, message any) []byte {
	t.Helper()
	data, err := encoding.GetCodecV2(xgrpc.FlatBuffersName).Marshal(message)
	require.NoError(t, err)
	t.Cleanup(data.Free)
	require.Len(t, data, 1)
	return data[0].ReadOnlyData()
}

// takeRequest decodes a snapshot through the production codec before taking
// ownership of its materialized request buffer.
func takeRequest(t *testing.T, source *aclsnapshot.Snapshot) (*aclsnapshot.Snapshot, []aclshm.ACLRule) {
	t.Helper()
	codec := encoding.GetCodecV2(xgrpc.FlatBuffersName)
	data, err := codec.Marshal(source.UpdateConfig())
	require.NoError(t, err)
	defer data.Free()
	var request aclfb.UpdateConfigRequest
	require.NoError(t, codec.Unmarshal(data, &request))
	snapshot, rules, err := aclsnapshot.TakeRequest(&request)
	require.NoError(t, err)
	return snapshot, rules
}

// Test_Snapshot_Ownership verifies that the two RPC roots share a stable
// buffer after builder reuse and after gRPC releases its input fragments.
func Test_Snapshot_Ownership(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	rules := snapshotRules()
	first, err := aclsnapshot.Build(builder, "edge", rules, "state4", "state6")
	require.NoError(t, err)
	rules[0].Actions[0].Kind = aclshm.ActionDeny
	_, err = aclsnapshot.Build(builder, "other", rules, "", "")
	require.NoError(t, err)

	update := wireBytes(t, first.UpdateConfig())
	show := wireBytes(t, first.ShowConfig())
	require.Same(t, &update[0], &show[0])
	var response aclfb.ShowConfigResponse
	require.True(t, response.InitFlatBuffer(show))
	require.Equal(t, "edge", string(response.Name()))
	require.Equal(t, "state4", string(response.FwtableNameV4()))
	require.Equal(t, "state6", string(response.FwtableNameV6()))
	require.Equal(t, 3, response.RulesLength())
	var rule aclfb.Rule
	require.True(t, response.Rules(&rule, 0))
	require.Equal(t, "clients", string(rule.Counter()))

	data := bytes.Clone(update)
	fragments := mem.BufferSlice{mem.SliceBuffer(data[:7]), mem.SliceBuffer(data[7:])}
	var request aclfb.UpdateConfigRequest
	codec := encoding.GetCodecV2(xgrpc.FlatBuffersName)
	require.NoError(t, codec.Unmarshal(fragments, &request))
	fragments.Free()
	clear(data)
	requestBytes := request.Table().Bytes
	require.NotEmpty(t, requestBytes)
	requestAddress := &requestBytes[0]
	received, decoded, err := aclsnapshot.TakeRequest(&request)
	require.NoError(t, err)
	require.Nil(t, request.Table().Bytes)
	require.True(t, first.Equal(received))
	require.Equal(t, snapshotRules(), decoded)
	receivedShow := wireBytes(t, received.ShowConfig())
	require.Same(t, requestAddress, &receivedShow[0])
	decoded[0].Transports[4].ICMPTypes[0] = 0
	decoded[0].Src6s[0] = filter.UnspecifiedIPv6
	require.True(t, first.Equal(received))
	require.Error(t, codec.Unmarshal(mem.BufferSlice{mem.SliceBuffer(update[:7])}, &request))
}

// Test_Snapshot_ConcurrentReads verifies that a new build can reuse the
// builder while concurrent readers still observe the old configuration.
func Test_Snapshot_ConcurrentReads(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	first, err := aclsnapshot.Build(builder, "edge", snapshotRules(), "", "")
	require.NoError(t, err)
	expected, err := aclsnapshot.Build(flatbuffers.NewBuilder(0), "edge", snapshotRules(), "", "")
	require.NoError(t, err)
	var group errgroup.Group
	for range 4 {
		group.Go(func() error {
			for range 10 {
				if !first.Equal(expected) {
					return errors.New("snapshot changed")
				}
			}
			return nil
		})
	}
	for range 10 {
		_, err := aclsnapshot.Build(builder, "next", snapshotRules(), "", "")
		require.NoError(t, err)
	}
	require.NoError(t, group.Wait())
	require.Equal(t, "edge", first.Name())
}

// Test_Snapshot_SharedVectors verifies that both sides reuse an ordered
// list only when every address, mask and repetition matches.
func Test_Snapshot_SharedVectors(t *testing.T) {
	first4 := xnetip.MustParseContiguous4("192.0.2.0/24")
	first6 := xnetip.MustParseBiContiguous("2001:db8::/32")
	second4, second6 := filter.UnspecifiedIPv4, filter.UnspecifiedIPv6
	sources4 := []xnetip.Contiguous[xnetip.Network4]{first4, second4}
	sources6 := []xnetip.BiContiguous{first6, second6}
	rules := []aclshm.ACLRule{
		{Kind: aclshm.RuleKindL3, Src4s: sources4, Src6s: sources6},
		{
			Kind:  aclshm.RuleKindL3,
			Dst4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/25"), second4},
			Dst6s: []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8::/33"), second6},
		},
		{
			Kind:  aclshm.RuleKindL3,
			Dst4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("198.51.100.0/24"), second4},
			Dst6s: []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db9::/32"), second6},
		},
		{
			Kind:  aclshm.RuleKindL3,
			Dst4s: []xnetip.Contiguous[xnetip.Network4]{second4, first4},
			Dst6s: []xnetip.BiContiguous{second6, first6},
		},
		{Kind: aclshm.RuleKindL3, Dst4s: append(sources4, second4), Dst6s: append(sources6, second6)},
		{
			Kind:  aclshm.RuleKindL3,
			Dst4s: []xnetip.Contiguous[xnetip.Network4]{first4, second4},
			Dst6s: []xnetip.BiContiguous{first6, second6},
		},
	}
	snapshot := buildSnapshot(t, rules)
	received, decoded := takeRequest(t, snapshot)
	var response aclfb.ShowConfigResponse
	require.True(t, response.InitFlatBuffer(wireBytes(t, received.ShowConfig())))
	var rule aclfb.Rule
	var network4 commonfb.IPv4Network
	var network6 commonfb.IPv6Network
	require.True(t, response.Rules(&rule, 0))
	require.True(t, rule.Sources4(&network4, 0))
	require.True(t, rule.Sources6(&network6, 0))
	start4, start6 := network4.Table().Pos, network6.Table().Pos
	last := len(rules) - 1
	for idx := 1; idx <= last; idx++ {
		require.True(t, response.Rules(&rule, idx))
		require.True(t, rule.Destinations4(&network4, 0))
		require.True(t, rule.Destinations6(&network6, 0))
		require.Equal(t, idx == last, start4 == network4.Table().Pos)
		require.Equal(t, idx == last, start6 == network6.Table().Pos)
	}
	require.Equal(t, rules, decoded)
	require.Same(t, &decoded[0].Src4s[0], &decoded[last].Dst4s[0])
	require.Same(t, &decoded[0].Src6s[0], &decoded[last].Dst6s[0])
}
