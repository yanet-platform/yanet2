package l3b_test

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// publisherV2Handoff is one assignment, profile and geometry that agree.
func publisherV2Handoff(t *testing.T) (*l3b.Config, *authority.InstanceProfile, authority.Block12Geometry) {
	t.Helper()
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
	// The profile reserves exactly the canonical block-12 length.
	blockBytes[12] = geometry.TotalBytes
	profile, err := authority.NewInstanceProfile(42, 2, 14, 14, blockBytes[:])
	require.NoError(t, err)
	_, digest, err := profile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	cfg := &l3b.Config{
		PublisherV2: &l3b.PublisherV2Assignment{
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
		},
	}
	return cfg, profile, geometry
}

// Test_PublisherBackendV2_RecoveryPrecedesValidate verifies the construction
// order: an unsettled handoff fails before the configuration is looked at, so
// incomplete recovery cannot be reported as a bad assignment.
func Test_PublisherBackendV2_RecoveryPrecedesValidate(t *testing.T) {
	cfg, profile, geometry := publisherV2Handoff(t)

	// The configuration is invalid on purpose: only recovery may be blamed.
	broken := *cfg
	assignment := *cfg.PublisherV2
	assignment.ExpectedWorkers = 0
	broken.PublisherV2 = &assignment

	for _, recovery := range []*l3b.PublisherV2Recovery{
		nil,
		{PreviousEpoch: 3, Epoch: 4},
		{PreviousEpoch: 3, Epoch: 4, Settled: false},
		{PreviousEpoch: 4, Epoch: 4, Settled: true},
		{PreviousEpoch: 0, Epoch: 4, Settled: true},
	} {
		backend, err := l3b.NewPublisherBackendV2(recovery, &broken, profile, geometry)
		require.Nil(t, backend)
		require.ErrorContains(t, err, "publisher_v2 recovery")
		require.NotContains(t, err.Error(), "expected_workers")
	}
}

// Test_PublisherBackendV2_AdmissionStartsClosed verifies that a settled epoch
// is still not admitted until the caller opens the shared admission, and that
// closing it again takes effect.
func Test_PublisherBackendV2_AdmissionStartsClosed(t *testing.T) {
	cfg, profile, geometry := publisherV2Handoff(t)
	recovery := &l3b.PublisherV2Recovery{PreviousEpoch: 3, Epoch: 4, Settled: true}

	backend, err := l3b.NewPublisherBackendV2(recovery, cfg, profile, geometry)
	require.NoError(t, err)
	require.Equal(t, uint64(4), backend.Epoch())
	require.Equal(t, geometry, backend.Geometry())
	require.False(t, backend.Admitted())

	// The admission is the shared writer-domain word, so a backend without a
	// bound participant cannot open anything. The bound path needs a mapped
	// instance and is exercised in the authority package.
	require.False(t, backend.Admit(), "an unbound backend has no domain to open")
	require.False(t, backend.Admitted())
	require.False(t, backend.CloseAdmission(), "an unbound backend has no domain to close")
	require.ErrorContains(t, backend.BindWriterDomain(nil), "requires the enrolled participant")
}

// Test_PublisherBackendV2_RefusesUnprotectedHandoff verifies that a settled
// epoch with mismatched geometry or no assignment never produces a backend.
func Test_PublisherBackendV2_RefusesUnprotectedHandoff(t *testing.T) {
	cfg, profile, geometry := publisherV2Handoff(t)
	recovery := &l3b.PublisherV2Recovery{PreviousEpoch: 3, Epoch: 4, Settled: true}

	shifted := geometry
	shifted.HealthOffset += 64
	backend, err := l3b.NewPublisherBackendV2(recovery, cfg, profile, shifted)
	require.Nil(t, backend)
	require.ErrorContains(t, err, "health_offset")

	backend, err = l3b.NewPublisherBackendV2(recovery, &l3b.Config{}, profile, geometry)
	require.Nil(t, backend)
	require.ErrorContains(t, err, "assignment is required")

	backend, err = l3b.NewPublisherBackendV2(recovery, nil, profile, geometry)
	require.Nil(t, backend)
	require.ErrorContains(t, err, "assignment is required")
}

// Test_PublisherBackendV2_RefusesProfileBlock12Length verifies that a profile
// whose block 12 reserves another length never yields a backend, whatever the
// digest of its other blocks says.
func Test_PublisherBackendV2_RefusesProfileBlock12Length(t *testing.T) {
	cfg, _, geometry := publisherV2Handoff(t)
	recovery := &l3b.PublisherV2Recovery{PreviousEpoch: 3, Epoch: 4, Settled: true}

	var blockBytes [14]uint64
	for idx := range blockBytes {
		blockBytes[idx] = 64
	}
	shortProfile, err := authority.NewInstanceProfile(42, 2, 14, 14, blockBytes[:])
	require.NoError(t, err)

	// The assignment must name this profile's own digest, otherwise the digest
	// gate refuses first and the length gate is never reached.
	shortInstance, shortDigest, err := shortProfile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	named := *cfg
	assignment := *cfg.PublisherV2
	assignment.ExpectedInstance = shortInstance
	assignment.ProfileDigest = hex.EncodeToString(shortDigest[:])
	named.PublisherV2 = &assignment

	backend, err := l3b.NewPublisherBackendV2(recovery, &named, shortProfile, geometry)
	require.Nil(t, backend)
	require.ErrorContains(t, err, "block 12 reserves")

	// The same short profile against the assignment that names the original
	// digest is refused as a digest mismatch, not by size.
	backend, err = l3b.NewPublisherBackendV2(recovery, cfg, shortProfile, geometry)
	require.Nil(t, backend)
	require.ErrorContains(t, err, "profile_digest")
}

// Test_PublisherBackendV2_FreshStartNeedsNoRecovery verifies that a first launch
// opens its own epoch without a substitute previous epoch or a Settled assertion.
func Test_PublisherBackendV2_FreshStartNeedsNoRecovery(t *testing.T) {
	cfg, profile, geometry := publisherV2Handoff(t)

	for _, start := range []*l3b.PublisherV2Start{nil, {Epoch: 0}} {
		backend, err := l3b.NewPublisherBackendV2Fresh(start, cfg, profile, geometry)
		require.Nil(t, backend)
		require.ErrorContains(t, err, "publisher_v2 start")
	}

	backend, err := l3b.NewPublisherBackendV2Fresh(&l3b.PublisherV2Start{Epoch: 1}, cfg, profile, geometry)
	require.NoError(t, err)
	require.Equal(t, uint64(1), backend.Epoch())
	require.False(t, backend.Admitted())

	// The assignment is still checked, and still before the handoff.
	backend, err = l3b.NewPublisherBackendV2Fresh(&l3b.PublisherV2Start{Epoch: 1}, &l3b.Config{}, profile, geometry)
	require.Nil(t, backend)
	require.ErrorContains(t, err, "assignment is required")
}

// Test_PublisherBackendV2_AttachAuthorityRejectsDetachedInputs verifies that no
// unbound input can produce a live writer or open admission.
func Test_PublisherBackendV2_AttachAuthorityRejectsDetachedInputs(t *testing.T) {
	cfg, profile, geometry := publisherV2Handoff(t)
	backend, err := l3b.NewPublisherBackendV2Fresh(
		&l3b.PublisherV2Start{Epoch: 1}, cfg, profile, geometry,
	)
	require.NoError(t, err)
	live, err := backend.AttachAuthority(nil, authority.Block11Capacity{}, 1)
	require.ErrorContains(t, err, "requires an attachment")
	require.Nil(t, live)
	require.False(t, backend.Admitted())

	var detached *l3b.PublisherBackendV2
	live, err = detached.AttachAuthority(
		&authority.InstanceParticipant{}, authority.Block11Capacity{}, 1,
	)
	require.Error(t, err)
	require.Nil(t, live)

	live, err = backend.AttachAuthority(
		&authority.InstanceParticipant{},
		authority.Block11Capacity{MutationSlots: 4, EpochRecoveries: 1}, 1,
	)
	require.Error(t, err)
	require.Nil(t, live)
	require.False(t, backend.Admitted())
}
