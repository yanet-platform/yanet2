package acl

import (
	"github.com/c2h5oh/datasize"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Config represents ACL module configuration
type Config struct {
	modulebase.BaseConfig `yaml:",inline"`
	// Classifier selects the lookup built for both address families.
	Classifier aclshm.Classifier `yaml:"classifier"`
}

// DefaultConfig returns default configuration
func DefaultConfig() *Config {
	return &Config{
		BaseConfig: modulebase.NewBaseConfig(64 * datasize.MB),
		Classifier: aclshm.ClassifierRFC,
	}
}

// Default resets Config to DefaultConfig.
func (m *Config) Default() {
	*m = *DefaultConfig()
}
