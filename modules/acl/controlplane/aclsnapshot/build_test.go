package aclsnapshot_test

import (
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
)

// Test_Snapshot_InvalidInput verifies that local builders enforce the rule
// constraints when no codec runs.
func Test_Snapshot_InvalidInput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*aclshm.ACLRule)
	}{
		{"unknown action", func(rule *aclshm.ACLRule) { rule.Actions[0].Kind = 99 }},
		{"unknown protocol", func(rule *aclshm.ACLRule) { rule.Transports[0].Protocol = 99 }},
		{"invalid flag mask", func(rule *aclshm.ACLRule) { rule.Transports[0].TCPFlags.Mask = 0 }},
		{"reversed port range", func(rule *aclshm.ACLRule) { rule.DstPortRanges[0].From = 81 }},
		{"invalid device name", func(rule *aclshm.ACLRule) { rule.Devices[0].Name = "\xff" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := snapshotRules()
			tc.change(&rules[0])
			snapshot, err := aclsnapshot.Build(flatbuffers.NewBuilder(0), "edge", rules, "", "")
			require.Error(t, err)
			require.Nil(t, snapshot)
		})
	}
}
