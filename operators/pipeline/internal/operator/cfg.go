package operator

import (
	"errors"
	"fmt"

	"go.uber.org/zap/zapcore"

	"github.com/yanet-platform/yanet2/common/go/debugserver"
	"github.com/yanet-platform/yanet2/common/go/logging"
	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
)

// Config is the top-level YAML configuration for yanet-pipeline-operator.
type Config struct {
	Logging   logging.Config            `yaml:"logging"`
	Debug     debugserver.Config        `yaml:"debug"`
	Server    operator.GRPCServerConfig `yaml:"server"`
	Gateways  []operator.GatewayConfig  `yaml:"gateways"`
	Register  operator.RegisterConfig   `yaml:"register"`
	Reconcile operator.ReconcileConfig  `yaml:"reconcile"`
	Pipelines []PipelineConfig          `yaml:"pipelines"`
	Devices   []DeviceConfig            `yaml:"devices"`
}

func (m *Config) Default() {
	*m = *DefaultConfig()
}

// LoggingConfig exposes the embedded logging configuration to the
// generic operator CLI helper.
func (m *Config) LoggingConfig() *logging.Config {
	return &m.Logging
}

// DebugConfig exposes the debug server configuration to the common
// command lifecycle.
func (m *Config) DebugConfig() *debugserver.Config {
	return &m.Debug
}

func (m *Config) Validate() error {
	if len(m.Gateways) == 0 {
		return errors.New("at least one gateway must be configured")
	}

	gatewayNames := map[string]struct{}{}
	for idx, gw := range m.Gateways {
		if _, dup := gatewayNames[gw.Name]; dup {
			return fmt.Errorf("duplicate gateway name %q at index %d", gw.Name, idx)
		}
		gatewayNames[gw.Name] = struct{}{}
	}

	pipelineNames := map[string]struct{}{}
	for idx, pipeline := range m.Pipelines {
		if _, dup := pipelineNames[pipeline.Name]; dup {
			return fmt.Errorf("duplicate pipeline name %q at index %d", pipeline.Name, idx)
		}
		pipelineNames[pipeline.Name] = struct{}{}
	}

	deviceNames := map[string]struct{}{}
	for idx, device := range m.Devices {
		if err := validateDevice(device, pipelineNames); err != nil {
			return fmt.Errorf("device at index %d: %w", idx, err)
		}
		if _, dup := deviceNames[device.Name]; dup {
			return fmt.Errorf("duplicate device name %q at index %d", device.Name, idx)
		}
		deviceNames[device.Name] = struct{}{}
	}

	return nil
}

// validateDevice checks one device entry: a known kind, the subtype
// constraints of that kind, and pipeline refs that resolve to a declared
// pipeline, because only declared pipelines are ever applied.
func validateDevice(device DeviceConfig, pipelineNames map[string]struct{}) error {
	switch device.Kind {
	case DeviceKindPlain:
	case DeviceKindVlan:
		if device.VLAN > maxVlanID {
			return fmt.Errorf("vlan %d must be in range 0..%d", device.VLAN, maxVlanID)
		}
	default:
		return fmt.Errorf("unknown kind %q", device.Kind)
	}

	for _, refs := range [][]PipelineRefConfig{device.Input, device.Output} {
		for idx, ref := range refs {
			if ref.BeforeSelection && (idx != 0 || ref.Weight != 0) {
				return fmt.Errorf("pipeline %q must be first with zero weight to run before selection", ref.Name)
			}
			if _, ok := pipelineNames[ref.Name]; !ok {
				return fmt.Errorf("references undeclared pipeline %q", ref.Name)
			}
		}
	}

	return nil
}

// DefaultConfig returns a Config populated with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		Logging: logging.Config{
			Level: zapcore.InfoLevel,
		},
		Server: operator.GRPCServerConfig{
			Endpoint: xcfg.MustNonEmptyString("[::1]:0"),
		},
		Reconcile: operator.ReconcileConfig{
			Interval:       xcfg.MustNonZero(operator.DefaultReconcileInterval),
			InitialBackoff: xcfg.MustNonZero(operator.DefaultReconcileInitialBackoff),
			MaxBackoff:     xcfg.MustNonZero(operator.DefaultReconcileMaxBackoff),
		},
		Register: operator.RegisterConfig{
			Interval: xcfg.MustNonZero(operator.DefaultRegisterInterval),
		},
	}
}
