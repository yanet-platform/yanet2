package aclsnapshot_test

import (
	"slices"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
)

// Test_Snapshot_Equal verifies that only transport alternatives can be
// reordered or repeated without changing the configuration.
func Test_Snapshot_Equal(t *testing.T) {
	original := buildSnapshot(t, snapshotRules())
	for _, tc := range []struct {
		name   string
		change func([]aclshm.ACLRule)
		equal  bool
	}{
		{"reordered alternatives", func(rules []aclshm.ACLRule) { slices.Reverse(rules[0].Transports) }, true},
		{"repeated alternative", func(rules []aclshm.ACLRule) {
			rules[0].Transports = append(rules[0].Transports, rules[0].Transports[0])
		}, true},
		{"clear flag becomes absent", func(rules []aclshm.ACLRule) { rules[0].Transports[0].TCPFlags.Mask = 2 }, false},
		{"any ICMP type becomes none", func(rules []aclshm.ACLRule) { rules[0].Transports[2].ICMPTypes = []uint32{} }, false},
		{"rule priority", func(rules []aclshm.ACLRule) { slices.Reverse(rules) }, false},
		{"action order", func(rules []aclshm.ACLRule) { slices.Reverse(rules[0].Actions) }, false},
		{"device order", func(rules []aclshm.ACLRule) { slices.Reverse(rules[0].Devices) }, false},
		{"different port", func(rules []aclshm.ACLRule) { rules[0].DstPortRanges[1].To++ }, false},
		{"different protocol", func(rules []aclshm.ACLRule) { rules[1].ProtoRanges[0].To++ }, false},
		{"different fragment", func(rules []aclshm.ACLRule) { rules[1].Fragment = 0 }, false},
		{"different counter", func(rules []aclshm.ACLRule) { rules[0].Counter = "other" }, false},
		{"different mask", func(rules []aclshm.ACLRule) {
			rules[0].Src6s[0] = xnetip.MustParseBiContiguous("2001:db8:1:0:abcd::/ffff:ffff:ffff:0:ffff:ffff::")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := snapshotRules()
			tc.change(rules)
			other := buildSnapshot(t, rules)
			require.Equal(t, tc.equal, original.Equal(other))
			require.Equal(t, tc.equal, other.Equal(original))
		})
	}
	other, err := aclsnapshot.Build(flatbuffers.NewBuilder(0), "edge", snapshotRules(), "state4", "other")
	require.NoError(t, err)
	require.False(t, original.Equal(other))
}

// Test_Snapshot_UnsharedVectors verifies that an independent writer can send
// separate copies of the same network list without triggering an update.
func Test_Snapshot_UnsharedVectors(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	writeNetwork := func() flatbuffers.UOffsetT {
		aclfb.RuleStartSources4Vector(builder, 1)
		commonfb.CreateIPv4Network(builder, 0xc0000200, 0xffffff00)
		return builder.EndVector(1)
	}
	sources, destinations := writeNetwork(), writeNetwork()
	require.NotEqual(t, sources, destinations)
	aclfb.RuleStart(builder)
	aclfb.RuleAddKind(builder, aclfb.RuleKindL3)
	aclfb.RuleAddSources4(builder, sources)
	aclfb.RuleAddDestinations4(builder, destinations)
	rules := builder.CreateVectorOfTables([]flatbuffers.UOffsetT{aclfb.RuleEnd(builder)})
	name := builder.CreateString("edge")
	aclfb.UpdateConfigRequestStart(builder)
	aclfb.UpdateConfigRequestAddRules(builder, rules)
	aclfb.UpdateConfigRequestAddName(builder, name)
	builder.Finish(aclfb.UpdateConfigRequestEnd(builder))

	var request aclfb.UpdateConfigRequest
	require.True(t, request.InitFlatBuffer(builder.FinishedBytes()))
	unshared, decoded, err := aclsnapshot.TakeRequest(&request)
	require.NoError(t, err)
	require.Nil(t, request.Table().Bytes)
	networks := []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/24")}
	require.Equal(t, networks, decoded[0].Src4s)
	require.Equal(t, networks, decoded[0].Dst4s)
	shared, err := aclsnapshot.Build(flatbuffers.NewBuilder(0), "edge", decoded, "", "")
	require.NoError(t, err)
	require.True(t, shared.Equal(unshared))
}
