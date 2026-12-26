package operator

import (
	"context"
	"fmt"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	vlanfb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanfb/v1"
)

// GatewayActuatorMetricsObserver receives semantic events from a
// single gateway actuator and translates them into metrics.
type GatewayActuatorMetricsObserver interface {
	OnResourceUpdated(kind string, err error)
}

// GatewayActuator applies a StateConfig to a single Gateway.
//
// Devices are applied one by one in list order, each preceded by the
// pipelines it references. Pipelines no device references are never
// applied, and nothing is ever deleted: a pipeline lingers on the Gateway
// until removed by hand.
type GatewayActuator struct {
	name      string
	conn      *grpc.ClientConn
	pipelines *ynfb.PipelineServiceClient
	plain     *plainfb.DevicePlainServiceClient
	vlan      *vlanfb.DeviceVlanServiceClient

	metrics GatewayActuatorMetricsObserver
	log     *zap.Logger
}

// NewGatewayActuator dials the Gateway endpoint and returns a ready-to-use
// actuator.
func NewGatewayActuator(
	cfg operator.GatewayConfig,
	options ...GatewayActuatorOption,
) (*GatewayActuator, error) {
	opts := newGatewayActuatorOptions()
	for _, option := range options {
		option(opts)
	}

	log := opts.Log.With(zap.String("gateway", cfg.Name))
	conn, err := operator.DialGateway(cfg, xgrpc.WithCertificateStoreLog(log))
	if err != nil {
		return nil, err
	}

	return &GatewayActuator{
		name:      cfg.Name,
		conn:      conn,
		pipelines: ynfb.NewPipelineServiceClient(conn),
		plain:     plainfb.NewDevicePlainServiceClient(conn),
		vlan:      vlanfb.NewDeviceVlanServiceClient(conn),
		metrics:   opts.Metrics,
		log:       log,
	}, nil
}

func (m *GatewayActuator) Close() error {
	return m.conn.Close()
}

// Apply pushes the state to the Gateway and stops at the first failure.
//
// Every update is an idempotent full replace, so the caller can retry the
// whole state after a failure.
func (m *GatewayActuator) Apply(ctx context.Context, state *StateConfig) error {
	if err := m.applyState(ctx, state); err != nil {
		return fmt.Errorf("failed to apply state to gateway %q: %w", m.name, err)
	}

	m.log.Info("applied state", zap.Int("devices", len(state.Devices)))
	return nil
}

// applyState walks the device list in order and pushes, per device, the
// pipelines it references and then the device itself, so a device never
// binds to a pipeline the Gateway has not accepted yet.
//
// A pipeline is pushed at most once per round however many devices
// reference it. The first failure aborts the walk with everything before
// it left applied on the Gateway.
func (m *GatewayActuator) applyState(ctx context.Context, state *StateConfig) error {
	lookup := map[string]PipelineConfig{}
	for _, pipeline := range state.Pipelines {
		lookup[pipeline.Name] = pipeline
	}

	applied := map[string]struct{}{}
	for _, device := range state.Devices {
		for _, refs := range [][]PipelineRefConfig{device.Input, device.Output} {
			for _, ref := range refs {
				if err := m.applyPipeline(ctx, lookup, applied, ref.Name); err != nil {
					return err
				}
			}
		}

		if err := m.applyDevice(ctx, device); err != nil {
			return err
		}
	}

	return nil
}

// applyPipeline pushes the named pipeline unless this round already did.
//
// Config validation rejects devices referencing undeclared pipelines, so
// the lookup miss only guards Apply callers that bypass Validate.
func (m *GatewayActuator) applyPipeline(
	ctx context.Context,
	lookup map[string]PipelineConfig,
	applied map[string]struct{},
	name string,
) error {
	if _, done := applied[name]; done {
		return nil
	}

	pipeline, ok := lookup[name]
	if !ok {
		return fmt.Errorf("pipeline %q is not declared", name)
	}

	_, err := m.pipelines.Update(ctx, ynfb.NewUpdatePipelineRequest(name, pipeline.Functions))
	m.metrics.OnResourceUpdated(kindPipeline, err)
	if err != nil {
		return fmt.Errorf("update pipeline %q: %w", name, err)
	}

	applied[name] = struct{}{}
	m.log.Debug("applied pipeline",
		zap.String("pipeline", name),
		zap.Strings("functions", pipeline.Functions),
	)
	return nil
}

// applyDevice pushes one device to the device adapter its kind selects.
func (m *GatewayActuator) applyDevice(ctx context.Context, device DeviceConfig) error {
	switch device.Kind {
	case DeviceKindPlain:
		_, err := m.plain.UpdateDevice(ctx, plainfb.NewUpdateDevicePlainRequest(device.Name, deviceBindings(device)))
		m.metrics.OnResourceUpdated(kindDevicePlain, err)
		if err != nil {
			return fmt.Errorf("update plain device %q: %w", device.Name, err)
		}

		m.log.Debug("applied plain device",
			zap.String("device", device.Name),
			zap.Strings("input", devicePipelineRefStrings(device.Input)),
			zap.Strings("output", devicePipelineRefStrings(device.Output)),
		)
	case DeviceKindVlan:
		request := vlanfb.NewUpdateDeviceVlanRequest(device.Name, deviceBindings(device), device.VLAN)
		_, err := m.vlan.UpdateDevice(ctx, request)
		m.metrics.OnResourceUpdated(kindDeviceVlan, err)
		if err != nil {
			return fmt.Errorf("update vlan device %q: %w", device.Name, err)
		}

		m.log.Debug("applied vlan device",
			zap.String("device", device.Name),
			zap.Uint32("vlan", device.VLAN),
			zap.Strings("input", devicePipelineRefStrings(device.Input)),
			zap.Strings("output", devicePipelineRefStrings(device.Output)),
		)
	default:
		return fmt.Errorf("apply device %q: unknown kind %q", device.Name, device.Kind)
	}

	return nil
}
