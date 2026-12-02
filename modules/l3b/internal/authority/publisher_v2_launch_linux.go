package authority

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
)

// PublisherV2LaunchEnv carries the exact v2 launch profile to the child.
//
// The value is the whole profile, not only its digest: both the control plane and
// the dataplane have to build the same InstanceProfile the supervisor
// provisioned, because attaching compares local expectations against the mapping.
// The control plane then verifies the profile against its configured assignment
// (PublisherV2Assignment.CheckProtectedHandoff), so an envelope that names
// another profile is refused by digest rather than trusted because it arrived
// over a pipe.
//
// The encoding is a fixed list of fifteen decimal fields separated by ':',
// because one of the readers is the dataplane, which is C. A single
// representation keeps both readers on the same bytes.
const PublisherV2LaunchEnv = "YANET_L3B_PUBLISHER_V2_LAUNCH"

// publisherV2LaunchFields is the exact field count the encoding carries.
const publisherV2LaunchFields = 15

// PublisherV2Launch is the profile a v2 cohort is provisioned with, plus the
// epoch it opens.
//
// It is a launch decision, not a value read from the backing: nothing here is
// recovered from an earlier run.
type PublisherV2Launch struct {
	Epoch        uint64
	Instance     uint64
	Participants uint32
	Guards       uint32
	Receipts     Block11Capacity
	Writer       Block12Capacity
	// Workers is the protected composition the sealed dataplane config
	// declares. It sizes block 7, so a launch that omits it cannot describe a
	// profile the dataplane would accept.
	Workers uint32
}

// PublisherV2FreshEpoch is the epoch a fresh instance owner opens.
//
// The owner sets the gate to this one epoch when it creates the instance
// (l3b_instance.h), so a supervisor that provisions a fresh backing can only
// serve a launch that names this epoch.
const PublisherV2FreshEpoch uint64 = 1

// PublisherV2CohortSize is the number of participants this launch starts: one
// control plane and one dataplane.
const PublisherV2CohortSize = 2

// ValidateFresh refuses a launch this supervisor cannot create.
//
// It is Validate plus the epoch a fresh owner actually opens: a launch that names
// another epoch describes a recovered instance, not one this path provisions, and
// it is refused before a backing exists.
func (m PublisherV2Launch) ValidateFresh() error {
	if err := m.Validate(); err != nil {
		return err
	}
	if m.Epoch != PublisherV2FreshEpoch {
		return fmt.Errorf(
			"publisher_v2 launch epoch %d is not the fresh epoch %d",
			m.Epoch, PublisherV2FreshEpoch,
		)
	}
	if m.Participants != PublisherV2CohortSize {
		return fmt.Errorf(
			"publisher_v2 launch names %d participants, but this launch starts %d",
			m.Participants, PublisherV2CohortSize,
		)
	}
	// D2 is addressed by the block-12 journal slot index, so the block-11 array
	// has to cover every admissible index. A smaller receipts capacity would
	// leave the top slots unresolvable, and the refusal happens before a backing
	// exists rather than at the first index past the end.
	if m.Receipts.MutationSlots < m.Writer.MutationSlots {
		return fmt.Errorf(
			"publisher_v2 launch provisions %d receipt slots for %d journal slots",
			m.Receipts.MutationSlots, m.Writer.MutationSlots,
		)
	}

	return nil
}

// Validate refuses a launch that cannot name a profile or an epoch.
func (m PublisherV2Launch) Validate() error {
	if m.Epoch == 0 {
		return errors.New("publisher_v2 launch needs an epoch to open")
	}
	if m.Instance == 0 {
		return errors.New("publisher_v2 launch needs an instance number")
	}
	if m.Participants == 0 || m.Guards == 0 {
		return errors.New("publisher_v2 launch needs participants and guards")
	}
	if m.Workers == 0 {
		return errors.New("publisher_v2 launch needs a worker composition")
	}
	// The guard extent is a function of the composition, so a launch that names
	// another number is refused by value.
	if guards := PublisherV2Guards(m.Workers); m.Guards != guards {
		return fmt.Errorf(
			"publisher_v2 launch names %d guards for %d workers, want %d",
			m.Guards, m.Workers, guards,
		)
	}
	if _, err := m.Profile(); err != nil {
		return err
	}

	return nil
}

// Profile builds the profile the envelope describes.
//
// It is an expectation, not an attachment: it lets a reader compare the envelope
// with a configured assignment and with the sealed manifest. The profile that is
// actually attached is built by the supervisor and the control plane from the
// worker count the sealed manifest proved, so this constructor is never the
// source of the protected number.
func (m PublisherV2Launch) Profile() (*InstanceProfile, error) {
	if m.Participants == 0 || m.Guards == 0 {
		return nil, errors.New("publisher_v2 launch needs participants and guards")
	}
	if m.Workers == 0 {
		return nil, errors.New("publisher_v2 launch needs a worker composition")
	}

	return NewPublisherV2Profile(
		m.Instance, m.Participants, m.Guards, m.Workers, m.Receipts, m.Writer,
	)
}

// EncodePublisherV2Launch serialises a launch for transport in the environment.
func EncodePublisherV2Launch(m PublisherV2Launch) (string, error) {
	if err := m.Validate(); err != nil {
		return "", err
	}
	fields := [...]uint64{
		m.Epoch,
		m.Instance,
		uint64(m.Participants),
		uint64(m.Guards),
		m.Receipts.MutationSlots,
		m.Receipts.EpochRecoveries,
		m.Writer.Permits,
		m.Writer.MutationSlots,
		m.Writer.TargetHeads,
		m.Writer.HealthAssignments,
		m.Writer.HealthStreams,
		m.Writer.HealthCheckers,
		m.Writer.HealthOutcomes,
		m.Writer.HealthObligations,
		uint64(m.Workers),
	}
	encoded := make([]string, len(fields))
	for index, value := range fields {
		encoded[index] = strconv.FormatUint(value, 10)
	}

	return strings.Join(encoded, ":"), nil
}

// DecodePublisherV2Launch parses a launch and refuses anything unexpected.
//
// The field count is exact and every field is a decimal unsigned number. A
// truncated value, an empty field, a sign or an overflow is an error: a launch
// this build does not understand must not silently provision a different cohort.
func DecodePublisherV2Launch(value string) (PublisherV2Launch, error) {
	if value == "" {
		return PublisherV2Launch{}, errors.New("publisher_v2 launch is empty")
	}
	fields := strings.Split(value, ":")
	if len(fields) != publisherV2LaunchFields {
		return PublisherV2Launch{}, fmt.Errorf(
			"publisher_v2 launch has %d fields, want %d",
			len(fields), publisherV2LaunchFields,
		)
	}
	parsed := make([]uint64, len(fields))
	for index, field := range fields {
		if field == "" {
			return PublisherV2Launch{}, fmt.Errorf("publisher_v2 launch field %d is empty", index)
		}
		number, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return PublisherV2Launch{}, fmt.Errorf("publisher_v2 launch field %d: %w", index, err)
		}
		parsed[index] = number
	}
	if parsed[2] > math.MaxUint32 || parsed[3] > math.MaxUint32 ||
		parsed[14] > math.MaxUint32 {
		return PublisherV2Launch{}, errors.New("publisher_v2 launch participants, guards and workers are 32-bit")
	}
	launch := PublisherV2Launch{
		Epoch:        parsed[0],
		Instance:     parsed[1],
		Participants: uint32(parsed[2]),
		Guards:       uint32(parsed[3]),
		Receipts: Block11Capacity{
			MutationSlots:   parsed[4],
			EpochRecoveries: parsed[5],
		},
		Writer: Block12Capacity{
			Permits:           parsed[6],
			MutationSlots:     parsed[7],
			TargetHeads:       parsed[8],
			HealthAssignments: parsed[9],
			HealthStreams:     parsed[10],
			HealthCheckers:    parsed[11],
			HealthOutcomes:    parsed[12],
			HealthObligations: parsed[13],
		},
		Workers: uint32(parsed[14]),
	}
	if err := launch.Validate(); err != nil {
		return PublisherV2Launch{}, err
	}

	return launch, nil
}

// InstallPublisherV2Launch puts the launch into this process's environment.
func InstallPublisherV2Launch(m PublisherV2Launch) error {
	value, err := EncodePublisherV2Launch(m)
	if err != nil {
		return err
	}

	return os.Setenv(PublisherV2LaunchEnv, value)
}

// LoadPublisherV2Launch reads the launch from the environment.
//
// Absence of the variable means this process is not a v2 cohort member. A present
// variable, including an empty one, must decode: an empty value is a broken
// transfer, not a request to fall back to v1.
func LoadPublisherV2Launch() (PublisherV2Launch, bool, error) {
	value, present := os.LookupEnv(PublisherV2LaunchEnv)
	if !present {
		return PublisherV2Launch{}, false, nil
	}
	launch, err := DecodePublisherV2Launch(value)

	return launch, true, err
}
