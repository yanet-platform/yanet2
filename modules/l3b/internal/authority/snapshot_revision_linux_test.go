package authority_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Test_AdvanceAcceptedSnapshot_Revisions verifies the revision rule of Design
// 3.3 on the composition itself: the three header revisions are independent and
// come from the predecessor, a create or delete advances exactly the list it
// touched, a virtual-service create or delete also advances its parent service,
// and a content replacement keeps every revision.
func Test_AdvanceAcceptedSnapshot_Revisions(t *testing.T) {
	previous := authority.AcceptedSnapshot{
		Predecessor: authority.AllocationRef{Location: 0x1000, Identity: 0x11},
		Services: []authority.SnapshotRow{
			{
				Name:           "alpha",
				Record:         authority.AllocationRef{Location: 0x2000, Identity: 0x21},
				MemberRevision: 4,
			},
			{
				Name:           "beta",
				Record:         authority.AllocationRef{Location: 0x2100, Identity: 0x22},
				MemberRevision: 9,
			},
		},
		VirtualServices: []authority.SnapshotRow{{
			Name:   "alpha-vs",
			Record: authority.AllocationRef{Location: 0x3000, Identity: 0x31},
		}},
		ModuleConfigs: []authority.SnapshotRow{{
			Name:   "gamma",
			Record: authority.AllocationRef{Location: 0x4000, Identity: 0x41},
		}},
		ServiceRevision:        5,
		VirtualServiceRevision: 7,
		ModuleConfigRevision:   11,
	}

	t.Run("initial state is non-zero", func(t *testing.T) {
		empty := authority.EmptyAcceptedSnapshot()
		require.Equal(t, authority.InitialSnapshotRevision, empty.ServiceRevision)
		require.Equal(t, authority.InitialSnapshotRevision, empty.VirtualServiceRevision)
		require.Equal(t, authority.InitialSnapshotRevision, empty.ModuleConfigRevision)
		require.Zero(t, empty.Predecessor.Location)
		require.Empty(t, empty.Services)
	})

	t.Run("service create advances only the service revision", func(t *testing.T) {
		next, err := authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{Services: 1})
		require.NoError(t, err)
		require.Equal(t, uint64(6), next.ServiceRevision)
		require.Equal(t, previous.VirtualServiceRevision, next.VirtualServiceRevision)
		require.Equal(t, previous.ModuleConfigRevision, next.ModuleConfigRevision)
		require.Equal(t, uint64(4), next.Services[0].MemberRevision)
	})

	t.Run("service delete advances the same one revision", func(t *testing.T) {
		next, err := authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{Services: -1})
		require.NoError(t, err)
		require.Equal(t, uint64(6), next.ServiceRevision)
		require.Equal(t, previous.VirtualServiceRevision, next.VirtualServiceRevision)
	})

	t.Run("module config change advances only its revision", func(t *testing.T) {
		next, err := authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{ModuleConfigs: 1})
		require.NoError(t, err)
		require.Equal(t, previous.ServiceRevision, next.ServiceRevision)
		require.Equal(t, previous.VirtualServiceRevision, next.VirtualServiceRevision)
		require.Equal(t, uint64(12), next.ModuleConfigRevision)
	})

	t.Run("virtual service change advances its parent service", func(t *testing.T) {
		next, err := authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{
			VirtualServices: 1,
			ParentService:   "alpha",
			ParentRecord:    previous.Services[0].Record,
		})
		require.NoError(t, err)
		require.Equal(t, uint64(8), next.VirtualServiceRevision)
		require.Equal(t, previous.ServiceRevision, next.ServiceRevision)
		require.Equal(t, previous.ModuleConfigRevision, next.ModuleConfigRevision)
		require.Equal(t, uint64(5), next.Services[0].MemberRevision)
		// Every other service keeps its value.
		require.Equal(t, uint64(9), next.Services[1].MemberRevision)
		// The predecessor is not modified in place.
		require.Equal(t, uint64(4), previous.Services[0].MemberRevision)
	})

	t.Run("a virtual service change without its exact parent is refused", func(t *testing.T) {
		_, err := authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{VirtualServices: 1})
		require.Error(t, err)
		_, err = authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{
			VirtualServices: 1,
			ParentService:   "missing",
			ParentRecord:    previous.Services[0].Record,
		})
		require.Error(t, err)
		// The name alone is not the parent: the reference has to be the object
		// the request named.
		_, err = authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{
			VirtualServices: 1,
			ParentService:   "alpha",
			ParentRecord:    previous.Services[1].Record,
		})
		require.Error(t, err)
	})

	t.Run("content replacement preserves every revision", func(t *testing.T) {
		next, err := authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{})
		require.NoError(t, err)
		require.Equal(t, previous.ServiceRevision, next.ServiceRevision)
		require.Equal(t, previous.VirtualServiceRevision, next.VirtualServiceRevision)
		require.Equal(t, previous.ModuleConfigRevision, next.ModuleConfigRevision)
		require.Equal(t, previous.Services, next.Services)
	})

	t.Run("a revision never wraps to zero", func(t *testing.T) {
		limit := previous
		limit.ServiceRevision = math.MaxUint64
		_, err := authority.AdvanceAcceptedSnapshot(limit, authority.SnapshotChange{Services: 1})
		require.Error(t, err)
		_, err = authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{
			ParentService:   "alpha",
			ParentRecord:    previous.Services[0].Record,
			VirtualServices: 1,
		})
		require.NoError(t, err)
	})

	t.Run("a change is one create or one delete", func(t *testing.T) {
		_, err := authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{Services: 2})
		require.Error(t, err)
	})

	t.Run("one operation changes one list", func(t *testing.T) {
		_, err := authority.AdvanceAcceptedSnapshot(previous, authority.SnapshotChange{
			Services:      1,
			ModuleConfigs: 1,
		})
		require.Error(t, err)
	})
}
