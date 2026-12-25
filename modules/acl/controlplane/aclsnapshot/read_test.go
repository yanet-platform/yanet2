package aclsnapshot_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
)

// repeatedRuleRequest builds a verified request with references to one rule.
func repeatedRuleRequest(
	t *testing.T, builder *flatbuffers.Builder, rule flatbuffers.UOffsetT, count int,
) aclfb.UpdateConfigRequest {
	t.Helper()
	rules := builder.CreateVectorOfTables(slices.Repeat([]flatbuffers.UOffsetT{rule}, count))
	name := builder.CreateString("edge")
	aclfb.UpdateConfigRequestStart(builder)
	aclfb.UpdateConfigRequestAddRules(builder, rules)
	aclfb.UpdateConfigRequestAddName(builder, name)
	builder.Finish(aclfb.UpdateConfigRequestEnd(builder))
	var request aclfb.UpdateConfigRequest
	require.True(t, request.InitFlatBuffer(builder.FinishedBytes()))
	return request
}

// Test_Snapshot_ActionCapacity verifies that the target capacity is checked
// before decoding any action, even one with an unknown kind.
func Test_Snapshot_ActionCapacity(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	const count = len(layout.AclTarget{}.Actions) + 1
	aclfb.RuleStartActionsVector(builder, count)
	for range count {
		aclfb.CreateAction(builder, 3)
	}
	actions := builder.EndVector(count)
	aclfb.RuleStart(builder)
	aclfb.RuleAddKind(builder, aclfb.RuleKindL2)
	aclfb.RuleAddActions(builder, actions)
	request := repeatedRuleRequest(t, builder, aclfb.RuleEnd(builder), 1)
	_, _, err := aclsnapshot.TakeRequest(&request)
	require.ErrorIs(t, err, aclshm.ErrInvalidRule)
}

// Test_Snapshot_SharedNames verifies that each name must leave room for its
// terminator, even when several rules share the same string.
func Test_Snapshot_SharedNames(t *testing.T) {
	const counterLimit = len(layout.Counter{}.Name) - 1
	const deviceLimit = len(layout.CpModuleDevice{}.Name) - 1
	for _, tc := range []struct {
		name          string
		counterLength int
		deviceLength  int
		accepted      bool
	}{
		{"longest names", counterLimit, deviceLimit, true},
		{"counter lacks terminator space", counterLimit + 1, deviceLimit, false},
		{"device lacks terminator space", counterLimit, deviceLimit + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			counter := builder.CreateString(strings.Repeat("c", tc.counterLength))
			name := builder.CreateString(strings.Repeat("d", tc.deviceLength))
			filterfb.DeviceStart(builder)
			filterfb.DeviceAddName(builder, name)
			devices := builder.CreateVectorOfTables([]flatbuffers.UOffsetT{filterfb.DeviceEnd(builder)})
			aclfb.RuleStart(builder)
			aclfb.RuleAddKind(builder, aclfb.RuleKindL2)
			aclfb.RuleAddCounter(builder, counter)
			aclfb.RuleAddDevices(builder, devices)
			request := repeatedRuleRequest(t, builder, aclfb.RuleEnd(builder), 4)
			_, rules, err := aclsnapshot.TakeRequest(&request)
			if tc.accepted {
				require.NoError(t, err)
				require.Len(t, rules, 4)
				return
			}
			require.ErrorIs(t, err, cpconfig.ErrInvalidName)
		})
	}
}

// Test_Snapshot_SharedPortRanges verifies that sharing is allowed while the
// combined storage for both directions fits the request budget.
func Test_Snapshot_SharedPortRanges(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    int
		accepted bool
	}{
		{"one rule shares both directions", 1, true},
		{"repeated rules exceed the budget", 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			const ranges = 16
			aclfb.RuleStartSrcPortRangesVector(builder, ranges)
			for idx := range uint32(ranges) {
				filterfb.CreatePortRange(builder, idx, idx)
			}
			ports := builder.EndVector(ranges)
			aclfb.RuleStart(builder)
			aclfb.RuleAddKind(builder, aclfb.RuleKindL4)
			aclfb.RuleAddSrcPortRanges(builder, ports)
			aclfb.RuleAddDstPortRanges(builder, ports)
			request := repeatedRuleRequest(t, builder, aclfb.RuleEnd(builder), tc.count)
			snapshot, rules, err := aclsnapshot.TakeRequest(&request)
			require.Nil(t, request.Table().Bytes)
			if tc.accepted {
				require.NoError(t, err)
				require.Len(t, rules[0].SrcPortRanges, ranges)
				require.Equal(t, rules[0].SrcPortRanges, rules[0].DstPortRanges)
				return
			}
			require.ErrorIs(t, err, aclshm.ErrInvalidRule)
			require.Nil(t, snapshot)
			require.Nil(t, rules)
		})
	}
}

// Test_Snapshot_InvalidRules verifies that a structurally valid request is
// rejected before an invalid value can be narrowed or used by the compiler.
func Test_Snapshot_InvalidRules(t *testing.T) {
	data := wireBytes(t, buildSnapshot(t, snapshotRules()).UpdateConfig())
	for _, tc := range []struct {
		name   string
		change func(*aclfb.Rule)
	}{
		{"reserved action", func(rule *aclfb.Rule) {
			var action aclfb.Action
			rule.Actions(&action, 0)
			action.MutateKind(3)
		}},
		{"port exceeds uint16", func(rule *aclfb.Rule) {
			var span filterfb.PortRange
			rule.DstPortRanges(&span, 0)
			span.MutateTo(65536)
		}},
		{"invalid IPv4 mask", func(rule *aclfb.Rule) {
			var network commonfb.IPv4Network
			rule.Sources4(&network, 0)
			network.Mask(nil).MutateAddr(0xff00ff00)
		}},
		{"invalid IPv6 half mask", func(rule *aclfb.Rule) {
			var network commonfb.IPv6Network
			rule.Sources6(&network, 0)
			network.Mask(nil).MutateLo(1)
		}},
		{"transport on L3", func(rule *aclfb.Rule) { rule.MutateKind(aclfb.RuleKindL3) }},
		{"invalid UTF-8", func(rule *aclfb.Rule) { rule.Counter()[0] = 0xff }},
		{"ICMP type exceeds uint8", func(rule *aclfb.Rule) {
			var transport aclfb.Transport
			var payload flatbuffers.Table
			var header aclfb.Icmp
			rule.Transports(&transport, 4)
			transport.Protocol(&payload)
			header.Init(payload.Bytes, payload.Pos)
			header.Types(nil).MutateValues(0, 256)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buffer := bytes.Clone(data)
			var rule aclfb.Rule
			aclfb.GetRootAsUpdateConfigRequest(buffer, 0).Rules(&rule, 0)
			tc.change(&rule)
			var request aclfb.UpdateConfigRequest
			require.True(t, request.InitFlatBuffer(buffer))
			snapshot, decoded, err := aclsnapshot.TakeRequest(&request)
			require.Error(t, err)
			require.Nil(t, snapshot)
			require.Nil(t, decoded)
			require.Nil(t, request.Table().Bytes)
		})
	}
}
