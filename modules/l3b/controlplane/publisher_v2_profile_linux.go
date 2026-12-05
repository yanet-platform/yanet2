package l3b

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// CheckLaunchProfile compares the configured identity with the received profile.
//
// The caller must have verified the transport of the launch profile separately.
func (m *PublisherV2Assignment) CheckLaunchProfile(profile *authority.InstanceProfile) error {
	if err := m.Validate(); err != nil {
		return err
	}
	instance, digest, err := profile.PublisherV2ProfileIdentity()
	if err != nil {
		return err
	}
	if m.ExpectedInstance != instance {
		return errors.New("publisher_v2 expected_instance does not match launch profile")
	}
	if !strings.EqualFold(m.ProfileDigest, hex.EncodeToString(digest[:])) {
		return errors.New("publisher_v2 profile_digest does not match launch profile")
	}
	return nil
}

// CheckLaunchComposition compares the configured worker count with the number the
// launch envelope carries.
//
// The envelope's number comes from the sealed dataplane config, so this is an
// independent comparison and not the source of block 7's size: the size travels
// in the profile, and a mismatch means the assignment and the protected
// composition describe different launches. It runs before the protected handoff,
// so the named refusal is not masked by a digest mismatch.
func (m *PublisherV2Assignment) CheckLaunchComposition(launch authority.PublisherV2Launch) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if m.ExpectedWorkers != launch.Workers {
		return fmt.Errorf(
			"publisher_v2 launch names %d workers, the assignment expects %d",
			launch.Workers, m.ExpectedWorkers,
		)
	}

	return nil
}

// CheckProtectedHandoff compares the whole protected handoff: the profile
// digest and identity, then the length the launch profile reserves for block 12,
// then the block-12 geometry the instance actually provisioned.
//
// The digest stays the first refusal, as before: a profile that is not the one
// the assignment names is reported as a digest mismatch. Only a profile that
// matches is measured, so the length refusal cannot mask a wrong profile.
//
// The length gate refuses a block that cannot hold the canonical total. Slack
// inside the block is legitimate, and the canonical total is checked separately
// against the handoff by CheckBlock12Geometry.
func (m *PublisherV2Assignment) CheckProtectedHandoff(profile *authority.InstanceProfile, actual authority.Block12Geometry) error {
	if err := m.CheckLaunchProfile(profile); err != nil {
		return err
	}
	reserved, ok := profile.Block12Bytes()
	if !ok {
		return errors.New("launch profile has no block 12")
	}
	if reserved < actual.TotalBytes {
		return fmt.Errorf(
			"launch profile block 12 reserves %d bytes, canonical layout %d",
			reserved, actual.TotalBytes,
		)
	}
	return m.CheckBlock12Geometry(actual)
}

// CheckBlock12Geometry refuses an instance whose block 12 differs from the
// assignment in any capacity, offset or total.
func (m *PublisherV2Assignment) CheckBlock12Geometry(actual authority.Block12Geometry) error {
	if err := m.Validate(); err != nil {
		return err
	}
	for _, field := range []struct {
		Name     string
		Assigned uint64
		Actual   uint64
	}{
		{"permit_capacity", uint64(m.PermitCapacity), actual.Capacity.Permits},
		{"mutation_slots", uint64(m.MutationSlots), actual.Capacity.MutationSlots},
		{"module_target_heads", uint64(m.ModuleTargetHeads), actual.Capacity.TargetHeads},
		{"health_assignments", uint64(m.HealthAssignments), actual.Capacity.HealthAssignments},
		{"health_streams", uint64(m.HealthStreams), actual.Capacity.HealthStreams},
		{"health_checkers", uint64(m.HealthCheckers), actual.Capacity.HealthCheckers},
		{"health_outcomes", uint64(m.HealthOutcomes), actual.Capacity.HealthOutcomes},
		{"health_disable_obligations", uint64(m.HealthDisableObligations), actual.Capacity.HealthObligations},
	} {
		if field.Assigned != field.Actual {
			return fmt.Errorf("block12 %s: assignment %d, instance %d", field.Name, field.Assigned, field.Actual)
		}
	}
	expected, ok := authority.Block12LayoutOf(actual.Capacity)
	if !ok {
		return errors.New("block12 capacities have no canonical layout")
	}
	for _, field := range []struct {
		Name     string
		Expected uint64
		Actual   uint64
	}{
		{"mutation_offset", expected.MutationOffset, actual.MutationOffset},
		{"target_heads_offset", expected.TargetHeadsOffset, actual.TargetHeadsOffset},
		{"health_offset", expected.HealthOffset, actual.HealthOffset},
		{"total_bytes", expected.TotalBytes, actual.TotalBytes},
	} {
		if field.Expected != field.Actual {
			return fmt.Errorf("block12 %s: canonical %d, instance %d", field.Name, field.Expected, field.Actual)
		}
	}
	return nil
}
