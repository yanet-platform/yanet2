package l3b

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"

	"github.com/c2h5oh/datasize"
	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
)

type Config struct {
	ffi.AttachConfig `yaml:",inline"`

	Endpoint    xcfg.NonEmptyString    `yaml:"endpoint"`
	Policy      *PolicyConfig          `yaml:"policy,omitempty"`
	PublisherV2 *PublisherV2Assignment `yaml:"publisher_v2,omitempty"`
}

// CheckLegacyAttachment refuses a publisher assignment on the legacy path.
func (m *Config) CheckLegacyAttachment() error {
	if m != nil && m.PublisherV2 != nil {
		return errors.New("publisher_v2 requires a v2 backend; legacy attachment is not allowed")
	}
	return nil
}

// PublisherV2Assignment holds the configured expectations for a v2 launch.
// It does not replace the supervisor's protected handoff.
type PublisherV2Assignment struct {
	ExpectedInstance         uint64                `yaml:"expected_instance"`
	ProfileDigest            string                `yaml:"profile_digest"`
	ExpectedWorkers          uint32                `yaml:"expected_workers"`
	PermitCapacity           uint32                `yaml:"permit_capacity"`
	MutationSlots            uint32                `yaml:"mutation_slots"`
	ModuleTargetHeads        uint32                `yaml:"module_target_heads"`
	MaxModuleCreatesPerEpoch uint32                `yaml:"max_module_creates_per_epoch"`
	RequiredModuleBindings   []xcfg.NonEmptyString `yaml:"required_module_bindings"`
	HealthAssignments        uint32                `yaml:"health_assignments"`
	HealthStreams            uint32                `yaml:"health_streams"`
	HealthCheckers           uint32                `yaml:"health_checkers"`
	HealthOutcomes           uint32                `yaml:"health_outcomes"`
	HealthDisableObligations uint32                `yaml:"health_disable_obligations"`
}

var moduleBindingName = regexp.MustCompile(`\A[A-Za-z0-9_.-]{1,255}\z`)

// Validate checks the assignment before comparing it to the protected handoff.
func (m *PublisherV2Assignment) Validate() error {
	if m == nil {
		return fmt.Errorf("publisher_v2 assignment is missing")
	}
	if m.ExpectedInstance == 0 {
		return fmt.Errorf("expected_instance must be nonzero")
	}
	var digest [sha256.Size]byte
	if len(m.ProfileDigest) != hex.EncodedLen(len(digest)) {
		return fmt.Errorf("profile_digest must contain %d hexadecimal bytes", len(digest))
	}
	if _, err := hex.Decode(digest[:], []byte(m.ProfileDigest)); err != nil {
		return fmt.Errorf("profile_digest: %w", err)
	}
	if m.ExpectedWorkers == 0 {
		return fmt.Errorf("expected_workers must be nonzero")
	}
	if m.PermitCapacity == 0 || m.PermitCapacity > 16384 {
		return fmt.Errorf("permit_capacity must be between 1 and 16384")
	}
	if m.MutationSlots == 0 {
		return fmt.Errorf("mutation_slots must be nonzero")
	}
	if err := m.CheckModuleTargetCapacity(0); err != nil {
		return err
	}
	if uint64(len(m.RequiredModuleBindings)) > uint64(m.ModuleTargetHeads) {
		return fmt.Errorf("required_module_bindings must fit module_target_heads")
	}
	for idx, binding := range m.RequiredModuleBindings {
		if !moduleBindingName.MatchString(binding.Unwrap()) {
			return fmt.Errorf("required_module_bindings[%d] must be a canonical object name", idx)
		}
		if idx > 0 && binding.Unwrap() <= m.RequiredModuleBindings[idx-1].Unwrap() {
			return fmt.Errorf("required_module_bindings must be unique and in lexical order")
		}
	}
	return nil
}

// CheckModuleTargetCapacity checks whether an epoch can hold its existing heads
// and its maximum number of new module incarnations without recycling slots.
func (m *PublisherV2Assignment) CheckModuleTargetCapacity(acceptedAtOpen uint64) error {
	heads := uint64(m.ModuleTargetHeads)
	if acceptedAtOpen > heads || uint64(m.MaxModuleCreatesPerEpoch) > heads-acceptedAtOpen {
		return fmt.Errorf("module_target_heads cannot hold the accepted modules and maximum epoch creates")
	}
	return nil
}

// PolicyConfig holds restart-scoped control-plane policy. Null and omitted
// values select defaults; an explicitly configured zero is not a default.
type PolicyConfig struct {
	CreatePermitLifetimeMS *PolicyMillis `yaml:"create_permit_lifetime_ms,omitempty"`
	WLCRecomputeIntervalMS *PolicyMillis `yaml:"wlc_recompute_interval_ms,omitempty"`
}

// PolicyMillis is a uint32 YAML integer, without implicit float conversion.
type PolicyMillis uint32

func (m *PolicyMillis) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!int" {
		return &xcfg.LineError{Line: node.Line, Err: fmt.Errorf("expected uint32 milliseconds")}
	}
	var value uint32
	if err := node.Decode(&value); err != nil {
		return err
	}
	*m = PolicyMillis(value)
	return nil
}

// Validate rejects inadmissible policy before any attachment or allocation.
func (m *PolicyConfig) Validate() error {
	if m == nil {
		return nil
	}
	if m.CreatePermitLifetimeMS != nil && *m.CreatePermitLifetimeMS == 0 {
		return fmt.Errorf("create_permit_lifetime_ms must be positive")
	}
	if m.WLCRecomputeIntervalMS != nil && (*m.WLCRecomputeIntervalMS < 10 || *m.WLCRecomputeIntervalMS > 20) {
		return fmt.Errorf("wlc_recompute_interval_ms must be between 10 and 20")
	}
	return nil
}

// Milliseconds returns the issuance and recomputation settings for a validated policy.
func (m *PolicyConfig) Milliseconds() (createPermitLifetime, wlcRecomputeInterval uint32) {
	createPermitLifetime, wlcRecomputeInterval = 300000, 20
	if m != nil {
		if m.CreatePermitLifetimeMS != nil {
			createPermitLifetime = uint32(*m.CreatePermitLifetimeMS)
		}
		if m.WLCRecomputeIntervalMS != nil {
			wlcRecomputeInterval = uint32(*m.WLCRecomputeIntervalMS)
		}
	}
	return createPermitLifetime, wlcRecomputeInterval
}

func DefaultConfig() *Config {
	return &Config{
		// A service's session table is the dominant allocation; the
		// default arena must hold at least one complete service.
		AttachConfig: ffi.DefaultAttachConfig(64 * datasize.MB),
		Endpoint:     xcfg.MustNonEmptyString("[::1]:0"),
	}
}

// Default resets Config to DefaultConfig.
func (m *Config) Default() {
	*m = *DefaultConfig()
}
