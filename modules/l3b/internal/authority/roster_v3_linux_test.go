package authority_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// Test_RosterV3Reader_AcceptsCanonicalViews verifies that open and closed
// images preserve the exact sealed reference, receipts, and launch states.
func Test_RosterV3Reader_AcceptsCanonicalViews(t *testing.T) {
	for _, tc := range []struct {
		name   string
		closed bool
	}{
		{name: "open launch", closed: false},
		{name: "closed launch", closed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view, accepted := testutils.ReadRosterV3Fixture(testutils.RosterV3Valid, tc.closed)
			require.True(t, accepted)
			require.True(t, view.GenericAccepted)
			require.Equal(t, uint64(100), view.Identity)
			require.Equal(t, uint64(41), view.Incarnation)
			require.Equal(t, uint64(2), view.Count)
			require.Equal(t, view.Identity, view.GenericIdentity)
			require.Equal(t, view.Incarnation, view.GenericIncarnation)
			require.Equal(t, view.Count, view.GenericCount)
			require.Equal(t, [2]uint64{102, 104}, view.Receipts)
			require.Equal(t, [2]uint64{1, 3}, view.States)
			require.Equal(t, tc.closed, view.Closed)
			require.True(t, view.Drained)
			require.False(t, view.DrainedAfterMismatch)
		})
	}
}

// Test_RosterReader_RejectsMalformedV3WithoutV2Fallback verifies that a v3
// format marker commits the shared reader to v3 validation.
func Test_RosterReader_RejectsMalformedV3WithoutV2Fallback(t *testing.T) {
	view, accepted := testutils.ReadRosterV3Fixture(
		testutils.RosterV3WrongVectorOffset,
		false,
	)
	require.False(t, accepted)
	require.False(t, view.GenericAccepted)
}

// Test_RosterV3Reader_RejectsMalformedViews verifies that every sealed field
// needed to locate or authenticate the launch vector is fail-closed.
func Test_RosterV3Reader_RejectsMalformedViews(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mutation testutils.RosterV3Mutation
	}{
		{name: "truncated total bytes", mutation: testutils.RosterV3TruncatedTotal},
		{name: "truncated block bytes", mutation: testutils.RosterV3TruncatedBlock},
		{name: "wrong state vector offset", mutation: testutils.RosterV3WrongVectorOffset},
		{name: "wrong state vector count", mutation: testutils.RosterV3WrongVectorCount},
		{name: "misaligned state vector", mutation: testutils.RosterV3MisalignedVector},
		{name: "unknown launch state", mutation: testutils.RosterV3UnknownState},
		{name: "malformed launch closed", mutation: testutils.RosterV3MalformedClosed},
		{name: "wrong block claim", mutation: testutils.RosterV3WrongClaim},
		{name: "wrong dataplane incarnation", mutation: testutils.RosterV3WrongIncarnation},
		{name: "wrong allocation identity", mutation: testutils.RosterV3WrongIdentity},
		{name: "wrong claim operation", mutation: testutils.RosterV3WrongOperation},
		{name: "bad worker sequence", mutation: testutils.RosterV3BadWorker},
		{name: "bad journal sequence", mutation: testutils.RosterV3BadJournal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, accepted := testutils.ReadRosterV3Fixture(tc.mutation, false)
			require.False(t, accepted)
		})
	}
}

// Test_RosterV3Closed_MalformedPostAcceptValueFailsClosed verifies that a
// mutable closure word corrupted after validation still reports closed.
func Test_RosterV3Closed_MalformedPostAcceptValueFailsClosed(t *testing.T) {
	view, accepted := testutils.ReadRosterV3Fixture(
		testutils.RosterV3MalformedClosedAfterAccept,
		false,
	)
	require.True(t, accepted)
	require.True(t, view.Closed)
}

// Test_RosterV2Reader_AcceptsCanonicalView verifies that direct and normalized
// readers preserve the legacy image and its receipt region.
func Test_RosterV2Reader_AcceptsCanonicalView(t *testing.T) {
	accepted := testutils.ReadRosterV2Fixture()
	require.True(t, accepted.Direct)
	require.True(t, accepted.Generic)
	require.True(t, accepted.Drained)
}
