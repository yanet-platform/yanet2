//go:build linux && (amd64 || arm64)

package retainedpolicy_test

import (
	"bytes"
	"encoding/binary"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/retainedpolicy"
	"google.golang.org/protobuf/types/known/emptypb"
)

// fixture returns isolated shared storage bracketed by live neighbor bytes.
func fixture(t *testing.T, size int) (*nativetest.Dataplane, []byte, []byte) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{CPMemory: 256 << 20})
	context := &dataplane.Instance().Cp.MemoryContext
	allocationSize := uintptr(size + 16)
	allocation := shmalloc.ContextAlloc(context, allocationSize)
	require.NotNil(t, allocation)
	t.Cleanup(func() {
		shmalloc.ContextFree(context, allocation, allocationSize)
	})
	memory := unsafe.Slice((*byte)(allocation), allocationSize)
	clear(memory)
	copy(memory[:8], "neighbor")
	copy(memory[len(memory)-8:], "neighbor")
	return dataplane, memory[8 : len(memory)-8], memory
}

// binding returns a valid tuple retaining the supplied rule order.
func binding(rules ...*aclpb.Rule) *pb.PolicyBinding {
	return &pb.PolicyBinding{Source: []byte("s"), Key: []byte("k"), Revision: []byte("v"), Policy: &pb.PolicyBinding_Rules{Rules: &pb.NativeRules{Rules: rules}}}
}

// rule returns a rule with exactly the supplied ordered actions.
func rule(tag string, kinds ...aclpb.ActionKind) *aclpb.Rule {
	result := &aclpb.Rule{Counter: tag}
	for _, kind := range kinds {
		result.Actions = append(result.Actions, &aclpb.Action{Kind: kind})
	}
	return result
}

// addressRule returns the donor's paired IPv4 and bi-contiguous IPv6 predicates.
func addressRule() *aclpb.Rule {
	result := rule("addr", aclpb.ActionKind_ACTION_KIND_PASS)
	result.Sources4 = []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{Addr: 0xc0000200}, Mask: &commonpb.IPv4Address{Addr: 0xffffff00}}}
	result.Destinations4 = result.Sources4
	result.Sources6 = []*commonpb.IPv6Network{{Addr: &commonpb.IPv6Address{Hi: 0x20010000ee000000, Lo: 0xab00000000000000}, Mask: &commonpb.IPv6Address{Hi: ^uint64(0), Lo: 0xff00000000000000}}}
	result.Destinations6 = result.Sources6
	return result
}

// frameAndTags independently assembles the frozen tuple and ordered tag stream.
func frameAndTags(t *testing.T, policy *pb.PolicyBinding) ([]byte, []byte) {
	t.Helper()
	content, err := policy.CanonicalContent()
	require.NoError(t, err)
	var frame, tags []byte
	for _, part := range [][]byte{policy.Source, policy.Key, policy.Revision} {
		frame = binary.BigEndian.AppendUint16(frame, uint16(len(part)))
		frame = append(frame, part...)
	}
	for _, item := range policy.GetRules().GetRules() {
		tags = binary.BigEndian.AppendUint32(tags, uint32(len(item.Counter)))
		tags = append(tags, item.Counter...)
	}
	return append(frame, content...), tags
}

// oracle evaluates protobuf predicates and ordered actions without classifiers.
func oracle(policy *pb.PolicyBinding, probe retainedpolicy.Probe) retainedpolicy.Result {
	for idx, item := range policy.GetRules().GetRules() {
		matched := len(item.Sources4) == 0 && len(item.Sources6) == 0
		if probe.Family == 4 && len(item.Sources4) != 0 {
			contains := func(networks []*commonpb.IPv4Network, address [16]byte) bool {
				value := binary.BigEndian.Uint32(address[:4])
				for _, network := range networks {
					if value&network.Mask.Addr == network.Addr.Addr&network.Mask.Addr {
						return true
					}
				}
				return false
			}
			matched = contains(item.Sources4, probe.Source) && contains(item.Destinations4, probe.Destination)
		}
		if probe.Family == 6 && len(item.Sources6) != 0 {
			contains := func(networks []*commonpb.IPv6Network, address [16]byte) bool {
				for _, network := range networks {
					if binary.BigEndian.Uint64(address[:8])&network.Mask.Hi == network.Addr.Hi&network.Mask.Hi && binary.BigEndian.Uint64(address[8:])&network.Mask.Lo == network.Addr.Lo&network.Mask.Lo {
						return true
					}
				}
				return false
			}
			matched = contains(item.Sources6, probe.Source) && contains(item.Destinations6, probe.Destination)
		}
		if !matched {
			continue
		}
		result := retainedpolicy.Result{Ordinal: uint32(idx), Word: 2}
		for _, action := range item.Actions {
			switch action.Kind {
			case aclpb.ActionKind_ACTION_KIND_COUNT:
				result.Count++
			case aclpb.ActionKind_ACTION_KIND_PASS:
				result.Word = 1
				return result
			case aclpb.ActionKind_ACTION_KIND_DENY:
				return result
			}
		}
		return result
	}
	return retainedpolicy.Result{Ordinal: classify.InvalidRule}
}

// donorProbes returns the five address probes from the pinned donor.
func donorProbes() []retainedpolicy.Probe {
	probes := make([]retainedpolicy.Probe, 5)
	probes[0].Family = 4
	copy(probes[0].Source[:], []byte{192, 0, 2, 1})
	copy(probes[0].Destination[:], []byte{192, 0, 2, 2})
	probes[1] = probes[0]
	probes[1].Destination[2] = 3
	probes[2].Family = 6
	for _, address := range []*[16]byte{&probes[2].Source, &probes[2].Destination} {
		address[0], address[1], address[4], address[8], address[15] = 0x20, 1, 0xee, 0xab, 3
	}
	probes[3] = probes[2]
	probes[3].Source[8]++
	probes[4] = probes[2]
	probes[4].Destination[0]++
	return probes
}

// Test_Policy_CapacityAndRoundTrip verifies exact donor capacities and orders.
func Test_Policy_CapacityAndRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		size                      int
		address, reverse, success bool
	}{
		{"unconditional2048", 2048, false, false, false},
		{"unconditional1MiB", 1 << 20, false, false, true},
		{"unconditional1MiBReversed", 1 << 20, false, true, true},
		{"address4096", 4096, true, false, false},
		{"address32MiB", 32 << 20, true, false, true},
		{"address32MiBReversed", 32 << 20, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, extent, memory := fixture(t, tc.size)
			rules := []*aclpb.Rule{rule("a", 1), rule("b", 0)}
			if tc.address {
				rules = []*aclpb.Rule{addressRule(), rule("fallback", 1)}
			}
			if tc.reverse {
				rules[0], rules[1] = rules[1], rules[0]
			}
			policy := binding(rules...)
			reference := retainedpolicy.Ref{Identity: 1, Location: 17}
			view, err := retainedpolicy.Build(extent, reference, policy)
			frame, tags := frameAndTags(t, policy)
			if !tc.success {
				require.ErrorIs(t, err, shmalloc.ErrNoMemory)
				root := (*layout.RetainedPolicyFixture)(unsafe.Pointer(unsafe.SliceData(extent)))
				require.Equal(t, reference.Identity, root.Identity)
				require.Zero(t, root.Complete)
				_, err = retainedpolicy.Open(extent, reference, frame, tags)
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				nativetest.Unpoison(extent)
				before := bytes.Clone(extent)
				view, err = retainedpolicy.Open(extent, reference, frame, tags)
				require.NoError(t, err)
				require.Equal(t, before, extent)
				for _, probe := range donorProbes() {
					probe.Reader = dataplane
					result, err := view.Lookup(probe)
					require.NoError(t, err)
					require.Equal(t, oracle(policy, probe), result)
				}
				require.Equal(t, before, extent)
			}
			require.Equal(t, []byte("neighbor"), memory[:8])
			require.Equal(t, []byte("neighbor"), memory[len(memory)-8:])
		})
	}
}

// Test_Policy_AsymmetricNetworks verifies that reversing either family's
// addresses changes a child classifier hit into a miss without writes.
func Test_Policy_AsymmetricNetworks(t *testing.T) {
	dataplane, extent, memory := fixture(t, 32<<20)
	directional := addressRule()
	directional.Destinations4 = []*commonpb.IPv4Network{{
		Addr: &commonpb.IPv4Address{Addr: 0xc6336400},
		Mask: &commonpb.IPv4Address{Addr: 0xffffff00},
	}}
	directional.Destinations6 = []*commonpb.IPv6Network{{
		Addr: &commonpb.IPv6Address{Hi: 0x20010db800000000, Lo: 0xcd00000000000000},
		Mask: &commonpb.IPv6Address{Hi: ^uint64(0), Lo: 0xff00000000000000},
	}}
	policy := binding(directional)
	require.NoError(t, policy.Validate())
	reference := retainedpolicy.Ref{Identity: 1, Location: 17}
	_, err := retainedpolicy.Build(extent, reference, policy)
	require.NoError(t, err)
	frame, tags := frameAndTags(t, policy)
	nativetest.Unpoison(extent)
	before := bytes.Clone(extent)
	view, err := retainedpolicy.Open(extent, reference, frame, tags)
	require.NoError(t, err)
	require.Equal(t, before, extent)
	forward4, forward6 := donorProbes()[0], donorProbes()[2]
	copy(forward4.Destination[:], []byte{198, 51, 100, 2})
	binary.BigEndian.PutUint64(forward6.Destination[:8], 0x20010db800000000)
	binary.BigEndian.PutUint64(forward6.Destination[8:], 0xcd00000000000002)
	reversed4, reversed6 := forward4, forward6
	reversed4.Source, reversed4.Destination = forward4.Destination, forward4.Source
	reversed6.Source, reversed6.Destination = forward6.Destination, forward6.Source
	for _, tc := range []struct {
		name  string
		probe retainedpolicy.Probe
		want  retainedpolicy.Result
	}{
		{name: "IPv4 forward hit", probe: forward4, want: retainedpolicy.Result{Ordinal: 0, Word: 1}},
		{name: "IPv4 reversed miss", probe: reversed4, want: retainedpolicy.Result{Ordinal: classify.InvalidRule}},
		{name: "IPv6 forward hit", probe: forward6, want: retainedpolicy.Result{Ordinal: 0, Word: 1}},
		{name: "IPv6 reversed miss", probe: reversed6, want: retainedpolicy.Result{Ordinal: classify.InvalidRule}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.probe.Reader = dataplane
			expected := oracle(policy, tc.probe)
			require.Equal(t, tc.want, expected)
			result, err := view.Lookup(tc.probe)
			require.NoError(t, err)
			require.Equal(t, expected, result)
			require.Equal(t, before, extent)
		})
	}
	require.Equal(t, []byte("neighbor"), memory[:8])
	require.Equal(t, []byte("neighbor"), memory[len(memory)-8:])
}

// Test_Policy_ActionsAndEmpty verifies ordered terminals and zero-word misses.
func Test_Policy_ActionsAndEmpty(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy *pb.PolicyBinding
	}{
		{"countPassDeny", binding(rule("a", 2, 0, 1, 2))},
		{"countDenyPass", binding(rule("a", 2, 1, 0))},
		{"countOnly", binding(rule("a", 2, 2))},
		{"denyAll", &pb.PolicyBinding{Source: []byte("s"), Key: []byte("k"), Revision: []byte("v"), Policy: &pb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, extent, _ := fixture(t, 1<<20)
			view, err := retainedpolicy.Build(extent, retainedpolicy.Ref{Identity: 1, Location: 1}, tc.policy)
			require.NoError(t, err)
			for _, probe := range donorProbes() {
				probe.Reader = dataplane
				result, err := view.Lookup(probe)
				require.NoError(t, err)
				require.Equal(t, oracle(tc.policy, probe), result)
			}
		})
	}
}

// Test_Policy_ValidationBeforeClaim verifies refusal leaves all bytes intact.
func Test_Policy_ValidationBeforeClaim(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy *pb.PolicyBinding
	}{
		{"unknownAction", binding(rule("a", 99))},
		{"unsupportedProtocol", binding(&aclpb.Rule{Counter: "a", Sources4: addressRule().Sources4, Destinations4: addressRule().Destinations4, ProtoRanges: []*filterpb.ProtoRange{{From: 65535, To: 65535}}, Actions: []*aclpb.Action{{Kind: 0}}})},
		{"nilBinding", nil},
		{"emptyRules", binding()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, extent, _ := fixture(t, 1<<20)
			before := bytes.Clone(extent)
			_, err := retainedpolicy.Build(extent, retainedpolicy.Ref{Identity: 1, Location: 1}, tc.policy)
			require.Error(t, err)
			require.Equal(t, before, extent)
		})
	}
}

// Test_Policy_UnsupportedPredicatesBeforeClaim verifies that otherwise valid
// port and fragment predicates are refused without claiming any extent bytes.
func Test_Policy_UnsupportedPredicatesBeforeClaim(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*aclpb.Rule)
	}{
		{name: "source port", configure: func(item *aclpb.Rule) {
			item.SrcPortRanges = []*filterpb.PortRange{{From: 80, To: 80}}
		}},
		{name: "destination port", configure: func(item *aclpb.Rule) {
			item.DstPortRanges = []*filterpb.PortRange{{From: 443, To: 443}}
		}},
		{name: "nonfragmented only", configure: func(item *aclpb.Rule) {
			item.Fragment = &filterpb.Fragment{Kind: filterpb.FragmentKind_None}
		}},
		{name: "fragmented only", configure: func(item *aclpb.Rule) {
			item.Fragment = &filterpb.Fragment{Kind: filterpb.FragmentKind_Frag}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := addressRule()
			tc.configure(item)
			policy := binding(item)
			require.NoError(t, policy.Validate())
			_, extent, memory := fixture(t, 1<<20)
			before := bytes.Clone(extent)
			_, err := retainedpolicy.Build(extent, retainedpolicy.Ref{Identity: 1, Location: 1}, policy)
			require.Error(t, err)
			require.Equal(t, before, extent)
			require.Equal(t, []byte("neighbor"), memory[:8])
			require.Equal(t, []byte("neighbor"), memory[len(memory)-8:])
		})
	}
}

// Test_Policy_OpenRefusesBinding verifies metadata checks cannot mutate storage.
func Test_Policy_OpenRefusesBinding(t *testing.T) {
	_, extent, _ := fixture(t, 1<<20)
	policy := binding(rule("a", 0))
	reference := retainedpolicy.Ref{Identity: 1, Location: 17}
	_, err := retainedpolicy.Build(extent, reference, policy)
	require.NoError(t, err)
	frame, tags := frameAndTags(t, policy)
	nativetest.Unpoison(extent)
	before := bytes.Clone(extent)
	for _, tc := range []struct {
		name        string
		reference   retainedpolicy.Ref
		frame, tags []byte
	}{
		{"identity", retainedpolicy.Ref{Identity: 2, Location: 17}, frame, tags},
		{"location", retainedpolicy.Ref{Identity: 1, Location: 18}, frame, tags},
		{"frame", reference, append(bytes.Clone(frame), 0), tags},
		{"tags", reference, frame, append(bytes.Clone(tags), 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := retainedpolicy.Open(extent, tc.reference, tc.frame, tc.tags)
			require.Error(t, err)
			require.Equal(t, before, extent)
		})
	}
	root := (*layout.RetainedPolicyFixture)(unsafe.Pointer(unsafe.SliceData(extent)))
	for _, tc := range []struct {
		name   string
		change func()
	}{
		{name: "targets alias frame", change: func() {
			root.TargetsOffset = root.FrameOffset
		}},
		{name: "targets alias tags", change: func() {
			root.TagsOffset = uint64(len(extent) - 256)
			copy(extent[root.TagsOffset:], tags)
			root.TargetsOffset = root.TagsOffset
		}},
		{name: "tags overlap frame tail", change: func() {
			root.FrameOffset = uint64(len(extent) - 256)
			root.TagsOffset = root.FrameOffset + root.FrameSize - 1
			copy(extent[root.FrameOffset:], frame)
			copy(extent[root.TagsOffset:], tags)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy(extent, before)
			tc.change()
			require.Equal(t, frame, extent[root.FrameOffset:root.FrameOffset+root.FrameSize])
			require.Equal(t, tags, extent[root.TagsOffset:root.TagsOffset+root.TagsSize])
			require.LessOrEqual(t, root.TargetsOffset+uint64(root.RuleCount)*16, uint64(len(extent)))
			frozen := bytes.Clone(extent)
			_, err := retainedpolicy.Open(extent, reference, frame, tags)
			require.Error(t, err)
			require.Equal(t, frozen, extent)
		})
	}
	copy(extent, before)
	root.FrameOffset = ^uint64(0)
	_, err = retainedpolicy.Open(extent, reference, frame, tags)
	require.Error(t, err)
	copy(extent, before)
	root.Complete = 0
	_, err = retainedpolicy.Open(extent, reference, frame, tags)
	require.Error(t, err)
}

// Test_Policy_OpenSpanBoundaries verifies that adjacent payloads and empty
// zero-offset spans remain valid without changing frozen bytes.
func Test_Policy_OpenSpanBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name         string
		empty        bool
		targetsFirst bool
	}{
		{name: "frame tags targets adjacent"},
		{name: "targets frame tags adjacent", targetsFirst: true},
		{name: "empty tags and targets at zero", empty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, extent, _ := fixture(t, 1<<20)
			policy := binding(rule("a", aclpb.ActionKind_ACTION_KIND_PASS))
			if tc.empty {
				policy.Policy = &pb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}}
			}
			reference := retainedpolicy.Ref{Identity: 1, Location: 17}
			_, err := retainedpolicy.Build(extent, reference, policy)
			require.NoError(t, err)
			frame, tags := frameAndTags(t, policy)
			nativetest.Unpoison(extent)
			root := (*layout.RetainedPolicyFixture)(unsafe.Pointer(unsafe.SliceData(extent)))
			if tc.empty {
				require.Zero(t, root.TagsOffset)
				require.Zero(t, root.TagsSize)
				require.Zero(t, root.TargetsOffset)
				require.Zero(t, root.RuleCount)
			} else {
				targets := bytes.Clone(extent[root.TargetsOffset : root.TargetsOffset+uint64(root.RuleCount)*16])
				root.FrameOffset = uint64(len(extent) - 256)
				if tc.targetsFirst {
					root.FrameOffset += uint64(len(targets))
				}
				root.TagsOffset = root.FrameOffset + uint64(len(frame))
				root.TargetsOffset = root.TagsOffset + uint64(len(tags))
				if tc.targetsFirst {
					root.TargetsOffset = root.FrameOffset - uint64(len(targets))
				}
				copy(extent[root.FrameOffset:], frame)
				copy(extent[root.TagsOffset:], tags)
				copy(extent[root.TargetsOffset:], targets)
			}
			before := bytes.Clone(extent)
			view, err := retainedpolicy.Open(extent, reference, frame, tags)
			require.NoError(t, err)
			require.Equal(t, before, extent)
			probe := donorProbes()[0]
			probe.Reader = dataplane
			result, err := view.Lookup(probe)
			require.NoError(t, err)
			require.Equal(t, oracle(policy, probe), result)
			require.Equal(t, before, extent)
		})
	}
}

// Test_Policy_NetworkMasks verifies /0, independent IPv6 halves and absent families.
func Test_Policy_NetworkMasks(t *testing.T) {
	for _, tc := range []struct {
		name string
		rule *aclpb.Rule
	}{
		{name: "IPv4 zero prefix", rule: &aclpb.Rule{Counter: "zero4", Sources4: []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}}, Destinations4: []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}}, Actions: []*aclpb.Action{{Kind: 0}}}},
		{name: "IPv6 zero prefix", rule: &aclpb.Rule{Counter: "zero6", Sources6: []*commonpb.IPv6Network{{Addr: &commonpb.IPv6Address{}, Mask: &commonpb.IPv6Address{}}}, Destinations6: []*commonpb.IPv6Network{{Addr: &commonpb.IPv6Address{}, Mask: &commonpb.IPv6Address{}}}, Actions: []*aclpb.Action{{Kind: 0}}}},
		{name: "IPv6 low half only", rule: &aclpb.Rule{Counter: "half6", Sources6: []*commonpb.IPv6Network{{Addr: &commonpb.IPv6Address{Lo: 0xab00000000000000}, Mask: &commonpb.IPv6Address{Lo: 0xff00000000000000}}}, Destinations6: []*commonpb.IPv6Network{{Addr: &commonpb.IPv6Address{Lo: 0xab00000000000000}, Mask: &commonpb.IPv6Address{Lo: 0xff00000000000000}}}, Actions: []*aclpb.Action{{Kind: 0}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, extent, _ := fixture(t, 32<<20)
			policy := binding(tc.rule)
			view, err := retainedpolicy.Build(extent, retainedpolicy.Ref{Identity: 1, Location: 1}, policy)
			require.NoError(t, err)
			nativetest.Unpoison(extent)
			before := bytes.Clone(extent)
			for _, probe := range donorProbes() {
				probe.Reader = dataplane
				result, err := view.Lookup(probe)
				require.NoError(t, err)
				require.Equal(t, oracle(policy, probe), result)
			}
			require.Equal(t, before, extent)
		})
	}
}

// Test_Policy_StorageRefusal verifies invalid storage and refs are not claimed.
func Test_Policy_StorageRefusal(t *testing.T) {
	_, extent, _ := fixture(t, 1<<20)
	policy := binding(rule("a", aclpb.ActionKind_ACTION_KIND_PASS))
	for _, tc := range []struct {
		name      string
		extent    []byte
		reference retainedpolicy.Ref
	}{
		{name: "unaligned", extent: extent[1:], reference: retainedpolicy.Ref{Identity: 1, Location: 1}},
		{name: "short root", extent: extent[:unsafe.Sizeof(layout.RetainedPolicyFixture{})-1], reference: retainedpolicy.Ref{Identity: 1, Location: 1}},
		{name: "zero identity", extent: extent, reference: retainedpolicy.Ref{Location: 1}},
		{name: "zero location", extent: extent, reference: retainedpolicy.Ref{Identity: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := bytes.Clone(extent)
			_, err := retainedpolicy.Build(tc.extent, tc.reference, policy)
			require.Error(t, err)
			require.Equal(t, before, extent)
		})
	}
	extent[len(extent)-1] = 1
	before := bytes.Clone(extent)
	_, err := retainedpolicy.Build(extent, retainedpolicy.Ref{Identity: 1, Location: 1}, policy)
	require.Error(t, err)
	require.Equal(t, before, extent)
}
