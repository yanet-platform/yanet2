package l3b

import (
	"fmt"

	"github.com/c2h5oh/datasize"
	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
)

type Config struct {
	ffi.AttachConfig `yaml:",inline"`

	Endpoint  xcfg.NonEmptyString  `yaml:"endpoint"`
	Policy    *PolicyConfig        `yaml:"policy,omitempty"`
	Publisher *PublisherAssignment `yaml:"publisher,omitempty"`
}

// PublisherAssignment is the director's independent expectation, not evidence
// that a backing exists or that its layout can hold a particular inventory.
type PublisherAssignment struct {
	PrepareFront        *FrontPreparation     `yaml:"prepare_front,omitempty"`
	InitializeCatalogue bool                  `yaml:"initialize_catalogue,omitempty"`
	Profile             PublisherProfile      `yaml:"profile"`
	Slot                xcfg.Required[uint32] `yaml:"slot"`
	Epoch               uint64                `yaml:"epoch"`
}

// FrontPreparation reserves private storage only; it creates no live Service or VS.
type FrontPreparation struct {
	Service    string `yaml:"service"`
	VS         string `yaml:"vs"`
	PolicyJSON string `yaml:"policy_json"`
	Slots      uint32 `yaml:"slots"`
}

// PolicyConfig holds restart-scoped control-plane policy. Null and omitted
// values select defaults; an explicitly configured zero is not a default.
type PolicyConfig struct {
	WLCRecomputeIntervalMS *PolicyMillis `yaml:"wlc_recompute_interval_ms,omitempty"`
}

// UnmarshalYAML refuses an override of the fixed create permit lifetime.
func (m *PolicyConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.MappingNode {
		for idx := 0; idx < len(node.Content); idx += 2 {
			key := node.Content[idx]
			if key.Value == "create_permit_lifetime_ms" {
				return &xcfg.LineError{Line: key.Line, Err: fmt.Errorf("create_permit_lifetime_ms is fixed and cannot be configured")}
			}
		}
	}
	type policyFields PolicyConfig
	return node.Decode((*policyFields)(m))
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
	if m.WLCRecomputeIntervalMS != nil && (*m.WLCRecomputeIntervalMS < 10 || *m.WLCRecomputeIntervalMS > 20) {
		return fmt.Errorf("wlc_recompute_interval_ms must be between 10 and 20")
	}
	return nil
}

// WLCRecomputeIntervalMilliseconds returns the validated recomputation policy.
func (m *PolicyConfig) WLCRecomputeIntervalMilliseconds() uint32 {
	if m != nil && m.WLCRecomputeIntervalMS != nil {
		return uint32(*m.WLCRecomputeIntervalMS)
	}
	return 20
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
