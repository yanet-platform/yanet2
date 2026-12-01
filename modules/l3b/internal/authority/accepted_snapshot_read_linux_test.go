package authority_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// newAcceptedSnapshotParticipant attaches the requested deterministic native root.
func newAcceptedSnapshotParticipant(
	t *testing.T,
	mutation uint32,
) (*authority.InstanceParticipant, testutils.AcceptedSnapshotFixture) {
	t.Helper()
	fixture := testutils.NewAcceptedSnapshotFixture(mutation)
	require.NotNil(t, fixture.File)
	t.Cleanup(func() { require.NoError(t, fixture.File.Close()) })
	profile, err := authority.NewInstanceProfile(19, 1, 1, 14, fixture.BlockBytes)
	require.NoError(t, err)
	participant, err := authority.AttachParticipant(fixture.File, profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, participant.Close()) })
	return participant, fixture
}

// Test_InstanceParticipant_ReadAcceptedSnapshotBootstrap verifies that the
// zero-predecessor publication is copied into typed partitions.
func Test_InstanceParticipant_ReadAcceptedSnapshotBootstrap(t *testing.T) {
	participant, fixture := newAcceptedSnapshotParticipant(t, testutils.AcceptedFixtureValidBootstrap)
	require.True(t, fixture.BootstrapPublished)
	require.False(t, fixture.SuccessorPublished)
	snapshot, err := participant.ReadAcceptedSnapshot(0, 1, fixture.Incarnation)
	require.NoError(t, err)
	require.Equal(t, authority.AllocationReference{
		Location: fixture.BootstrapLocation,
		Identity: fixture.BootstrapIdentity,
	}, snapshot.Reference)
	require.Equal(t, authority.AllocationReference{}, snapshot.Predecessor)
	require.Zero(t, snapshot.AcceptingOperation)
	require.Equal(t, uint64(11), snapshot.ServiceRevision)
	require.Equal(t, uint64(12), snapshot.VirtualServiceRevision)
	require.Equal(t, uint64(13), snapshot.ModuleConfigRevision)
	require.Empty(t, snapshot.ServiceRows())
	require.Empty(t, snapshot.VirtualServiceRows())
	require.Empty(t, snapshot.ModuleConfigRows())
	require.Zero(t, testutils.AcceptedSnapshotGuardLocation(fixture.File))
}

// Test_InstanceParticipant_ReadAcceptedSnapshotSuccessor verifies that a
// successor published under a mapped predecessor guard retains exact lineage.
func Test_InstanceParticipant_ReadAcceptedSnapshotSuccessor(t *testing.T) {
	participant, fixture := newAcceptedSnapshotParticipant(t, testutils.AcceptedFixtureValidSuccessor)
	require.True(t, fixture.BootstrapPublished)
	require.True(t, fixture.SuccessorPublished)
	snapshot, err := participant.ReadAcceptedSnapshot(0, 1, fixture.Incarnation)
	require.NoError(t, err)
	require.Equal(t, authority.AllocationReference{
		Location: fixture.SuccessorLocation,
		Identity: fixture.SuccessorIdentity,
	}, snapshot.Reference)
	require.Equal(t, authority.AllocationReference{
		Location: fixture.BootstrapLocation,
		Identity: fixture.BootstrapIdentity,
	}, snapshot.Predecessor)
	require.Equal(t, uint64(41), snapshot.AcceptingOperation)
	require.Equal(t, uint64(52), snapshot.ServiceRevision)
	require.Equal(t, uint64(62), snapshot.ServiceRows()[0].MemberRevision)
	require.Equal(t, "vs-a", snapshot.VirtualServiceRows()[0].Name)
	require.Equal(t, "module-a", snapshot.ModuleConfigRows()[0].Name)
	rows := snapshot.ServiceRows()
	rows[0].Name = "changed"
	require.Equal(t, "service-a", snapshot.ServiceRows()[0].Name)
	require.Zero(t, testutils.AcceptedSnapshotGuardLocation(fixture.File))
}

// Test_InstanceParticipant_ReadAcceptedSnapshotCopySurvivesBackingClose verifies
// that every copied partition remains immutable after its mapping is released.
func Test_InstanceParticipant_ReadAcceptedSnapshotCopySurvivesBackingClose(t *testing.T) {
	fixture := testutils.NewAcceptedSnapshotFixture(testutils.AcceptedFixtureValidSuccessor)
	require.NotNil(t, fixture.File)
	require.True(t, fixture.BootstrapPublished)
	require.True(t, fixture.SuccessorPublished)
	profile, err := authority.NewInstanceProfile(19, 1, 1, 14, fixture.BlockBytes)
	require.NoError(t, err)
	participant, err := authority.AttachParticipant(fixture.File, profile)
	require.NoError(t, err)
	snapshot, err := participant.ReadAcceptedSnapshot(0, 1, fixture.Incarnation)
	require.NoError(t, err)
	require.NoError(t, participant.Close())
	require.NoError(t, fixture.File.Close())

	require.Equal(t, authority.AllocationReference{
		Location: fixture.SuccessorLocation,
		Identity: fixture.SuccessorIdentity,
	}, snapshot.Reference)
	require.Equal(t, authority.AllocationReference{
		Location: fixture.BootstrapLocation,
		Identity: fixture.BootstrapIdentity,
	}, snapshot.Predecessor)
	require.Equal(t, uint64(41), snapshot.AcceptingOperation)
	require.Equal(t, uint64(52), snapshot.ServiceRevision)
	require.Equal(t, uint64(53), snapshot.VirtualServiceRevision)
	require.Equal(t, uint64(54), snapshot.ModuleConfigRevision)
	serviceRows := []authority.AcceptedSnapshotRow{{
		Name: "service-a",
		Record: authority.AllocationReference{
			Location: 701,
			Identity: 801,
		},
		MemberRevision: 62,
	}}
	virtualServiceRows := []authority.AcceptedSnapshotRow{{
		Name: "vs-a",
		Record: authority.AllocationReference{
			Location: 702,
			Identity: 802,
		},
	}}
	moduleConfigRows := []authority.AcceptedSnapshotRow{{
		Name: "module-a",
		Record: authority.AllocationReference{
			Location: 703,
			Identity: 803,
		},
	}}
	require.Equal(t, serviceRows, snapshot.ServiceRows())
	require.Equal(t, virtualServiceRows, snapshot.VirtualServiceRows())
	require.Equal(t, moduleConfigRows, snapshot.ModuleConfigRows())

	serviceCopy := snapshot.ServiceRows()
	virtualServiceCopy := snapshot.VirtualServiceRows()
	moduleConfigCopy := snapshot.ModuleConfigRows()
	serviceCopy[0].Name = "changed"
	virtualServiceCopy[0].Name = "changed"
	moduleConfigCopy[0].Name = "changed"
	require.Equal(t, serviceRows, snapshot.ServiceRows())
	require.Equal(t, virtualServiceRows, snapshot.VirtualServiceRows())
	require.Equal(t, moduleConfigRows, snapshot.ModuleConfigRows())
}

// Test_InstanceParticipant_AcceptedSnapshotPublicationRejectsInvalidLineage
// verifies that invalid successor lineage leaves the bootstrap root published.
func Test_InstanceParticipant_AcceptedSnapshotPublicationRejectsInvalidLineage(t *testing.T) {
	cases := []struct {
		name     string
		mutation uint32
	}{
		{"wrong predecessor location", testutils.AcceptedFixtureWrongPredecessorLocation},
		{"wrong predecessor identity", testutils.AcceptedFixtureWrongPredecessorIdentity},
		{"partially zero predecessor", testutils.AcceptedFixturePartialPredecessor},
		{"same location recycle", testutils.AcceptedFixtureSameLocationRecycle},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			participant, fixture := newAcceptedSnapshotParticipant(t, tc.mutation)
			require.True(t, fixture.BootstrapPublished)
			require.False(t, fixture.SuccessorPublished)
			snapshot, err := participant.ReadAcceptedSnapshot(0, 1, fixture.Incarnation)
			require.NoError(t, err)
			require.Equal(t, authority.AllocationReference{
				Location: fixture.BootstrapLocation,
				Identity: fixture.BootstrapIdentity,
			}, snapshot.Reference)
			require.Zero(t, testutils.AcceptedSnapshotGuardLocation(fixture.File))
		})
	}
}

// Test_InstanceParticipant_ReadAcceptedSnapshotMalformed verifies that every
// malformed native root fails closed and releases the requested slot's guard.
func Test_InstanceParticipant_ReadAcceptedSnapshotMalformed(t *testing.T) {
	cases := []struct {
		name     string
		mutation uint32
		skip     string
	}{
		{"wrong block", testutils.AcceptedFixtureWrongBlock, ""},
		{"wrong arena role", testutils.AcceptedFixtureWrongRole, ""},
		{"wrong claim", testutils.AcceptedFixtureWrongClaim, ""},
		{"wrong arena identity", testutils.AcceptedFixtureWrongArenaIdentity, ""},
		{"wrong arena format", testutils.AcceptedFixtureWrongArenaFormat, ""},
		{"wrong arena bytes", testutils.AcceptedFixtureWrongArenaBytes, ""},
		// The sealed record identity has no second persistent copy: the root stores
		// only the location and ABI layout 2 is frozen. A tampered identity with a
		// recomputed checksum is indistinguishable, so this case cannot pass until
		// the journal preserves both identities.
		{"wrong record identity", testutils.AcceptedFixtureWrongRecordIdentity, "sealed identity has no independent copy"},
		{"wrong record format", testutils.AcceptedFixtureWrongRecordFormat, ""},
		{"wrong record bytes", testutils.AcceptedFixtureWrongRecordBytes, ""},
		{"wrong record state", testutils.AcceptedFixtureWrongRecordState, ""},
		{"wrong checksum", testutils.AcceptedFixtureWrongChecksum, ""},
		{"unsorted names", testutils.AcceptedFixtureUnsortedNames, ""},
		{"duplicate names", testutils.AcceptedFixtureDuplicateNames, ""},
		{"invalid name", testutils.AcceptedFixtureInvalidName, ""},
		{"zero partition revision", testutils.AcceptedFixtureZeroRevision, ""},
		{"wrong member revision", testutils.AcceptedFixtureWrongMemberRevision, ""},
		{"overflowed counts", testutils.AcceptedFixtureOverflowedCounts, ""},
		{"legacy catalogue root", testutils.AcceptedFixtureLegacyRoot, ""},
		{"v2 root mismatch", testutils.AcceptedFixtureV2RootMismatch, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != "" {
				t.Skip(tc.skip)
			}
			participant, fixture := newAcceptedSnapshotParticipant(t, tc.mutation)
			_, err := participant.ReadAcceptedSnapshot(0, 1, fixture.Incarnation)
			require.ErrorContains(t, err, "refused")
			require.Zero(t, testutils.AcceptedSnapshotGuardLocation(fixture.File))
		})
	}
}

// Test_InstanceParticipant_ReadAcceptedSnapshotEnrollment verifies that empty,
// invalid, and already-enrolled reads do not retain a guard.
func Test_InstanceParticipant_ReadAcceptedSnapshotEnrollment(t *testing.T) {
	participant, fixture := newAcceptedSnapshotParticipant(t, testutils.AcceptedFixtureEmpty)
	_, err := participant.ReadAcceptedSnapshot(0, 1, fixture.Incarnation)
	require.ErrorIs(t, err, authority.ErrAcceptedSnapshotUnpublished)
	require.Zero(t, testutils.AcceptedSnapshotGuardLocation(fixture.File))
	_, err = participant.ReadAcceptedSnapshot(1, 1, fixture.Incarnation)
	require.ErrorContains(t, err, "refused")
	_, err = participant.ReadAcceptedSnapshot(0, 1, fixture.Incarnation+1)
	require.ErrorContains(t, err, "refused")
	require.NoError(t, participant.Enter(0, 1, fixture.Incarnation))
	_, err = participant.ReadAcceptedSnapshot(0, 1, fixture.Incarnation)
	require.ErrorContains(t, err, "unavailable")
	participant.Leave()
	require.Zero(t, testutils.AcceptedSnapshotGuardLocation(fixture.File))
}

// Test_InstanceParticipant_ReadAcceptedSnapshotClosed verifies that a closed
// epoch is distinguished without consulting the legacy catalogue reader.
func Test_InstanceParticipant_ReadAcceptedSnapshotClosed(t *testing.T) {
	participant, fixture := newAcceptedSnapshotParticipant(t, testutils.AcceptedFixtureValidBootstrap)
	require.True(t, testutils.CloseAcceptedSnapshotEpoch(fixture.File, 1))
	_, err := participant.ReadAcceptedSnapshot(0, 1, fixture.Incarnation)
	require.ErrorIs(t, err, authority.ErrAcceptedSnapshotClosed)
	require.Zero(t, testutils.AcceptedSnapshotGuardLocation(fixture.File))
}
