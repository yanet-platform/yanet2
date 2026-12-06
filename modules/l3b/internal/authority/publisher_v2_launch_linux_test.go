package authority_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// publisherV2LaunchFixture is one launch that names a valid 14-block profile.
func publisherV2LaunchFixture() authority.PublisherV2Launch {
	return authority.PublisherV2Launch{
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
}

// Test_PublisherV2Launch_RoundTrip verifies that the transported launch rebuilds
// the same profile identity the sender provisioned.
func Test_PublisherV2Launch_RoundTrip(t *testing.T) {
	launch := publisherV2LaunchFixture()
	profile, err := launch.Profile()
	require.NoError(t, err)
	instance, digest, err := profile.PublisherV2ProfileIdentity()
	require.NoError(t, err)

	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	decoded, err := authority.DecodePublisherV2Launch(encoded)
	require.NoError(t, err)
	require.Equal(t, launch, decoded)

	decodedProfile, err := decoded.Profile()
	require.NoError(t, err)
	decodedInstance, decodedDigest, err := decodedProfile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	require.Equal(t, instance, decodedInstance)
	require.Equal(t, digest, decodedDigest)
}

// Test_PublisherV2Profile_Block7HoldsTheComposition verifies that block 7 is
// sized from the protected worker count, not from the guest bootstrap block, and
// that the Go sizing is the dataplane's own arithmetic.
func Test_PublisherV2Profile_Block7HoldsTheComposition(t *testing.T) {
	launch := publisherV2LaunchFixture()
	launch.Workers = 1
	one, err := launch.Profile()
	require.NoError(t, err)
	_, bytes, ok := one.BlockExtent(authority.PublisherV2ReadyBlock)
	require.True(t, ok)
	// 48-byte header, one 24-byte row and one 8-byte launch-state cell.
	require.Equal(t, uint64(80), bytes)

	launch.Workers = 3
	three, err := launch.Profile()
	require.NoError(t, err)
	_, bytes, ok = three.BlockExtent(authority.PublisherV2ReadyBlock)
	require.True(t, ok)
	require.Equal(t, uint64(48+3*32), bytes)
	require.Equal(t, bytes, authority.PublisherV2RosterBytes(3))

	// The same numbers from the dataplane header, not from another Go helper:
	// the two implementations have to agree for every composition a launch can
	// name.
	for workers := uint32(1); workers <= 8; workers++ {
		require.Equal(t, testutils.DataplaneRosterBytes(workers),
			authority.PublisherV2RosterBytes(workers),
			"worker composition %d", workers)
	}
}

// Test_PublisherV2Launch_RefusesMalformedTransport verifies that a launch this
// build cannot describe is refused instead of being partially understood.
func Test_PublisherV2Launch_RefusesMalformedTransport(t *testing.T) {
	encoded, err := authority.EncodePublisherV2Launch(publisherV2LaunchFixture())
	require.NoError(t, err)

	for name, value := range map[string]string{
		"empty":        "",
		"short":        "1:42:2:14",
		"long":         encoded + ":0",
		"empty field":  "1:42::14:4:2:16:4:8:3:1:6:4:2:1",
		"signed":       "1:+42:2:14:4:2:16:4:8:3:1:6:4:2:1",
		"non-numeric":  "1:42:two:14:4:2:16:4:8:3:1:6:4:2:1",
		"huge slots":   "1:42:2:14:99999999999999999999:2:16:4:8:3:1:6:4:2:1",
		"huge guards":  "1:42:2:99999999999999999999:4:2:16:4:8:3:1:6:4:2:1",
		"sizeof guard": "1:42:2:4294967296:4:2:16:4:8:3:1:6:4:2:1",
		"zero epoch":   "0:42:2:14:4:2:16:4:8:3:1:6:4:2:1",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := authority.DecodePublisherV2Launch(value)
			require.Error(t, err)
		})
	}
}

// Test_PublisherV2Launch_RefusesIncompleteProfile verifies that an epoch, an
// instance and the profile capacities are all required.
func Test_PublisherV2Launch_RefusesIncompleteProfile(t *testing.T) {
	for name, mutate := range map[string]func(*authority.PublisherV2Launch){
		"epoch":        func(m *authority.PublisherV2Launch) { m.Epoch = 0 },
		"instance":     func(m *authority.PublisherV2Launch) { m.Instance = 0 },
		"slot":         func(m *authority.PublisherV2Launch) { m.Participants = 0 },
		"guards":       func(m *authority.PublisherV2Launch) { m.Guards = 0 },
		"writer":       func(m *authority.PublisherV2Launch) { m.Writer.Permits = 0 },
		"receipts":     func(m *authority.PublisherV2Launch) { m.Receipts.MutationSlots = 0 },
		"workers":      func(m *authority.PublisherV2Launch) { m.Workers = 0 },
		"guard extent": func(m *authority.PublisherV2Launch) { m.Guards++ },
	} {
		t.Run(name, func(t *testing.T) {
			launch := publisherV2LaunchFixture()
			mutate(&launch)
			_, err := authority.EncodePublisherV2Launch(launch)
			require.Error(t, err)
		})
	}
}

// Test_LoadPublisherV2Launch verifies that absence is not a request and a present
// value, including an empty one, never falls back.
func Test_LoadPublisherV2Launch(t *testing.T) {
	prior, had := os.LookupEnv(authority.PublisherV2LaunchEnv)
	require.NoError(t, os.Unsetenv(authority.PublisherV2LaunchEnv))
	t.Cleanup(func() {
		if had {
			require.NoError(t, os.Setenv(authority.PublisherV2LaunchEnv, prior))
		}
	})
	_, requested, err := authority.LoadPublisherV2Launch()
	require.NoError(t, err)
	require.False(t, requested)

	launch := publisherV2LaunchFixture()
	require.NoError(t, authority.InstallPublisherV2Launch(launch))
	loaded, requested, err := authority.LoadPublisherV2Launch()
	require.NoError(t, err)
	require.True(t, requested)
	require.Equal(t, launch, loaded)

	// An empty value is a broken transfer, not an absent one.
	t.Setenv(authority.PublisherV2LaunchEnv, "")
	_, requested, err = authority.LoadPublisherV2Launch()
	require.True(t, requested)
	require.ErrorContains(t, err, "is empty")
}

// Test_PublisherV2Launch_ValidateFresh verifies that only the epoch a fresh owner
// opens is accepted by the provisioning path.
func Test_PublisherV2Launch_ValidateFresh(t *testing.T) {
	launch := publisherV2LaunchFixture()
	require.Equal(t, uint64(1), authority.PublisherV2FreshEpoch)
	require.NoError(t, launch.ValidateFresh())

	launch.Epoch = 2
	require.ErrorContains(t, launch.ValidateFresh(), "is not the fresh epoch")
	require.NoError(t, launch.Validate(), "the envelope itself still decodes")

	// D2 is addressed by the journal slot index: a receipts array smaller than
	// the journal leaves the top slots unresolvable and is refused before a
	// backing exists.
	launch = publisherV2LaunchFixture()
	launch.Receipts.MutationSlots = 1
	require.ErrorContains(t, launch.ValidateFresh(), "receipt slots")
	require.NoError(t, launch.Validate())
}
