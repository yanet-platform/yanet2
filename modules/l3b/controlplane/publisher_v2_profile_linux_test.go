package l3b_test

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Test_PublisherV2Assignment_CheckLaunchProfile verifies that a matching ABI
// and mapping size cannot substitute for identical protected block geometry.
func Test_PublisherV2Assignment_CheckLaunchProfile(t *testing.T) {
	var blockBytes [14]uint64
	for idx := range blockBytes {
		blockBytes[idx] = 64
	}
	profile, err := authority.NewInstanceProfile(42, 2, 14, 14, blockBytes[:])
	require.NoError(t, err)
	instance, digest, err := profile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	require.Equal(t, uint64(42), instance)
	assignment := l3b.PublisherV2Assignment{
		ExpectedInstance: 42,
		ExpectedWorkers:  1,
		PermitCapacity:   1,
		MutationSlots:    1,
		ProfileDigest:    strings.ToUpper(hex.EncodeToString(digest[:])),
	}

	same, err := authority.NewInstanceProfile(42, 2, 14, 14, blockBytes[:])
	require.NoError(t, err)
	otherInstance, err := authority.NewInstanceProfile(43, 2, 14, 14, blockBytes[:])
	require.NoError(t, err)
	fewerBlocks, err := authority.NewInstanceProfile(42, 2, 14, 14, blockBytes[:13])
	require.NoError(t, err)
	fewerClaims, err := authority.NewInstanceProfile(42, 2, 14, 13, blockBytes[:])
	require.NoError(t, err)
	blockBytes[12] += 8
	blockBytes[13] -= 8
	shifted, err := authority.NewInstanceProfile(42, 2, 14, 14, blockBytes[:])
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		profile *authority.InstanceProfile
		failure string
	}{
		{name: "identical independently derived profile", profile: same},
		{name: "wrong instance", profile: otherInstance, failure: "expected_instance"},
		{name: "wrong block count", profile: fewerBlocks, failure: "14-block"},
		{name: "wrong claims per participant", profile: fewerClaims, failure: "14 claims"},
		{name: "missing profile", failure: "14-block"},
		{name: "shifted blocks with unchanged total", profile: shifted, failure: "profile_digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := assignment.CheckLaunchProfile(tc.profile)
			if tc.failure == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.failure)
		})
	}
}

// Test_PublisherV2Assignment_CheckLaunchComposition verifies that the protected
// worker count is compared with the assignment by number, before the digest.
func Test_PublisherV2Assignment_CheckLaunchComposition(t *testing.T) {
	launch := authority.PublisherV2Launch{
		Epoch:        1,
		Instance:     42,
		Participants: 2,
		Guards:       10,
		Workers:      1,
		Receipts: authority.Block11Capacity{
			MutationSlots:   4,
			EpochRecoveries: 2,
		},
		Writer: authority.Block12Capacity{
			Permits:           16,
			MutationSlots:     4,
			TargetHeads:       8,
			HealthAssignments: 3,
			HealthStreams:     1,
			HealthCheckers:    6,
			HealthOutcomes:    4,
			HealthObligations: 2,
		},
	}
	profile, err := launch.Profile()
	require.NoError(t, err)
	_, digest, err := profile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	assignment := l3b.PublisherV2Assignment{
		ExpectedInstance:  42,
		ExpectedWorkers:   1,
		PermitCapacity:    16,
		MutationSlots:     4,
		ModuleTargetHeads: 8,
		ProfileDigest:     hex.EncodeToString(digest[:]),
	}
	require.NoError(t, assignment.CheckLaunchComposition(launch))

	assignment.ExpectedWorkers = 2
	require.ErrorContains(t, assignment.CheckLaunchComposition(launch), "workers")
}

// Test_PublisherV2Assignment_CheckBlock12Geometry verifies that the protected
// handoff refuses any instance whose block 12 differs from the assignment in a
// capacity, an offset or the total, and that the digest still binds the profile.
func Test_PublisherV2Assignment_CheckBlock12Geometry(t *testing.T) {
	capacity := authority.Block12Capacity{
		Permits:           16,
		MutationSlots:     4,
		TargetHeads:       8,
		HealthAssignments: 3,
		HealthStreams:     1,
		HealthCheckers:    6,
		HealthOutcomes:    4,
		HealthObligations: 2,
	}
	geometry, ok := authority.Block12LayoutOf(capacity)
	require.True(t, ok)

	var blockBytes [14]uint64
	for idx := range blockBytes {
		blockBytes[idx] = 64
	}
	// Block 12 is the one the handoff binds to the canonical layout.
	blockBytes[12] = geometry.TotalBytes
	profile, err := authority.NewInstanceProfile(42, 2, 14, 14, blockBytes[:])
	require.NoError(t, err)
	_, digest, err := profile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	assignment := l3b.PublisherV2Assignment{
		ExpectedInstance:         42,
		ExpectedWorkers:          1,
		PermitCapacity:           16,
		MutationSlots:            4,
		ModuleTargetHeads:        8,
		HealthAssignments:        3,
		HealthStreams:            1,
		HealthCheckers:           6,
		HealthOutcomes:           4,
		HealthDisableObligations: 2,
		ProfileDigest:            hex.EncodeToString(digest[:]),
	}

	require.NoError(t, assignment.CheckProtectedHandoff(profile, geometry))

	shifted := geometry
	shifted.TargetHeadsOffset += 8
	shifted.TotalBytes += 8
	require.ErrorContains(t, assignment.CheckBlock12Geometry(shifted), "target_heads_offset")

	shrunk := geometry
	shrunk.TotalBytes -= 8
	require.ErrorContains(t, assignment.CheckBlock12Geometry(shrunk), "total_bytes")

	fewerHeads := geometry
	fewerHeads.Capacity.TargetHeads--
	require.ErrorContains(t, assignment.CheckBlock12Geometry(fewerHeads), "module_target_heads")

	noObligations := geometry
	noObligations.Capacity.HealthObligations = 0
	require.ErrorContains(t, assignment.CheckBlock12Geometry(noObligations), "health_disable_obligations")

	// The canonical layout refuses capacities it cannot provision, so the
	// geometry comparison never sees a guessed layout.
	_, ok = authority.Block12LayoutOf(authority.Block12Capacity{})
	require.False(t, ok)

	// The digest stays part of the same handoff.
	otherProfile, err := authority.NewInstanceProfile(42, 2, 14, 14, blockBytes[:13])
	require.NoError(t, err)
	require.ErrorContains(t, assignment.CheckProtectedHandoff(otherProfile, geometry), "14-block")

	// A profile whose block 12 cannot hold the canonical layout is refused by
	// length. The assignment here expects that profile's own digest, so the
	// length gate is exercised on its own and does not depend on the digest gate
	// firing first.
	shortBlocks := blockBytes
	shortBlocks[12] = 64
	shortProfile, err := authority.NewInstanceProfile(42, 2, 14, 14, shortBlocks[:])
	require.NoError(t, err)
	shortInstance, shortDigest, err := shortProfile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	shortAssignment := assignment
	shortAssignment.ExpectedInstance = shortInstance
	shortAssignment.ProfileDigest = hex.EncodeToString(shortDigest[:])
	require.ErrorContains(t, shortAssignment.CheckProtectedHandoff(shortProfile, geometry), "block 12 reserves")

	// The same short profile against the assignment that names the original
	// digest is refused as a digest mismatch, not by size: the digest stays the
	// first refusal.
	require.ErrorContains(t, assignment.CheckProtectedHandoff(shortProfile, geometry), "profile_digest")

	// Slack inside block 12 is legitimate: a profile that reserves more than the
	// canonical total passes the handoff with its own digest, and the total is
	// still checked separately against the layout.
	slackBlocks := blockBytes
	slackBlocks[12] = geometry.TotalBytes + 4096
	slackProfile, err := authority.NewInstanceProfile(42, 2, 14, 14, slackBlocks[:])
	require.NoError(t, err)
	slackInstance, slackDigest, err := slackProfile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	slackAssignment := assignment
	slackAssignment.ExpectedInstance = slackInstance
	slackAssignment.ProfileDigest = hex.EncodeToString(slackDigest[:])
	require.NoError(t, slackAssignment.CheckProtectedHandoff(slackProfile, geometry))

	// The same slack profile with a total that no longer matches the canonical
	// layout is still refused.
	drifted := geometry
	drifted.TotalBytes += 8
	require.ErrorContains(t, slackAssignment.CheckProtectedHandoff(slackProfile, drifted), "total_bytes")

	// A missing assignment is refused, not dereferenced, on both entry points
	// and on the assignment check itself.
	var missing *l3b.PublisherV2Assignment
	require.ErrorContains(t, missing.Validate(), "assignment is missing")
	require.ErrorContains(t, missing.CheckLaunchProfile(profile), "assignment is missing")
	require.ErrorContains(t, missing.CheckBlock12Geometry(geometry), "assignment is missing")
	require.ErrorContains(t, missing.CheckProtectedHandoff(profile, geometry), "assignment is missing")

	// The digest gate still fires for a profile whose block 12 has the right
	// length and whose instance matches.
	movedBlocks := blockBytes
	movedBlocks[0] += 8
	movedProfile, err := authority.NewInstanceProfile(42, 2, 14, 14, movedBlocks[:])
	require.NoError(t, err)
	require.ErrorContains(t, assignment.CheckProtectedHandoff(movedProfile, geometry), "profile_digest")
}
