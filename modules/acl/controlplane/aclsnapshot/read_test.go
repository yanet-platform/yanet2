package aclsnapshot_test

import (
	"bytes"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
)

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
