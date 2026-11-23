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

	Endpoint xcfg.NonEmptyString `yaml:"endpoint"`
	Policy   *PolicyConfig       `yaml:"policy,omitempty"`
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
