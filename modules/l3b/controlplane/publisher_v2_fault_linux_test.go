package l3b

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// SetPublisherV2AfterPlanFault installs the cut between a create's plan and its
// journal slot for one test; nil restores production behaviour.
func SetPublisherV2AfterPlanFault(t *testing.T, fault func() error) {
	t.Helper()
	publisherV2AfterPlanFault = fault
	t.Cleanup(func() { publisherV2AfterPlanFault = nil })
}

// AbandonPublisherV2Plan publishes a real reservation at the next journal index
// and stops before the slot exists, leaving the residue a killed writer leaves.
func AbandonPublisherV2Plan(t *testing.T, live *PublisherV2Authority) {
	t.Helper()
	require.NotNil(t, live)
	require.NotNil(t, live.participant)
	require.NotNil(t, live.backend)
	epoch := live.backend.Epoch()
	require.NotZero(t, epoch)
	index, err := live.participant.JournalNextIndex(epoch)
	require.NoError(t, err)
	root, err := live.participant.ResolveAcceptedSnapshotRoot(epoch)
	require.NoError(t, err)
	_, _, err = live.participant.PlanObjectAppends(
		epoch, index, index+1, root.Ref, 0,
		authority.AcceptedSnapshotBlockA,
		len(root.Services), len(root.VirtualServices), len(root.ModuleConfigs),
		6,
		[]authority.ObjectAppend{{
			Reference: 0,
			Block:     authority.VirtualServiceBlock,
			Bytes:     authority.VirtualServiceRecordBytes,
		}},
	)
	require.NoError(t, err)
}
