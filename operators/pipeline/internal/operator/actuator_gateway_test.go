package operator_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
	op "github.com/yanet-platform/yanet2/operators/pipeline/internal/operator"
)

// fakeGateway records every update the pipeline operator drives in arrival
// order as "pipeline:<name>", "plain:<name>" or "vlan:<name>", keeps the
// last request per name and fails the updates its failure maps name.
type fakeGateway struct {
	ynfb.UnimplementedGatewayServer

	pipelineFailures map[string]error
	plainFailures    map[string]error
	vlanFailures     map[string]error

	mu        sync.Mutex
	calls     []string
	pipelines map[string]*ynfb.Pipeline
	plain     map[string]*commonfb.DeviceT
	vlan      map[string]*vlanpb.UpdateDeviceVlanRequest
}

// fakePipelineService adapts the shared fakeGateway to PipelineService.
type fakePipelineService struct {
	ynfb.UnimplementedPipelineServiceServer
	gateway *fakeGateway
}

// Update records the pipeline update and applies the configured failure.
func (m *fakePipelineService) Update(
	ctx context.Context,
	req *ynfb.UpdatePipelineRequest,
) (*xgrpc.FlatBuffer[ynfb.UpdatePipelineResponse], error) {
	return m.gateway.updatePipeline(req)
}

// fakePlainService adapts the shared fakeGateway to DevicePlainService.
type fakePlainService struct {
	plainfb.UnimplementedDevicePlainServiceServer
	gateway *fakeGateway
}

// UpdateDevice records the plain device update and applies the configured
// failure.
func (m *fakePlainService) UpdateDevice(
	ctx context.Context,
	req *plainfb.UpdateDevicePlainRequest,
) (*xgrpc.FlatBuffer[plainfb.UpdateDevicePlainResponse], error) {
	return m.gateway.updatePlainDevice(req)
}

// fakeVlanService adapts the shared fakeGateway to DeviceVlanService.
type fakeVlanService struct {
	vlanpb.UnimplementedDeviceVlanServiceServer
	gateway *fakeGateway
}

// UpdateDevice records the vlan device update and applies the configured
// failure.
func (m *fakeVlanService) UpdateDevice(
	ctx context.Context,
	req *vlanpb.UpdateDeviceVlanRequest,
) (*vlanpb.UpdateDeviceVlanResponse, error) {
	return m.gateway.updateVlanDevice(req)
}

func (m *fakeGateway) updatePipeline(
	req *ynfb.UpdatePipelineRequest,
) (*xgrpc.FlatBuffer[ynfb.UpdatePipelineResponse], error) {
	pipeline := req.Pipeline(nil)
	name := string(pipeline.Id(nil).Name())

	m.mu.Lock()
	defer m.mu.Unlock()

	m.calls = append(m.calls, "pipeline:"+name)
	m.pipelines[name] = pipeline
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.UpdatePipelineResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.UpdatePipelineResponse](builder), m.pipelineFailures[name]
}

func (m *fakeGateway) updatePlainDevice(
	req *plainfb.UpdateDevicePlainRequest,
) (*xgrpc.FlatBuffer[plainfb.UpdateDevicePlainResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	name := string(req.Name())
	m.calls = append(m.calls, "plain:"+name)
	m.plain[name] = req.Device(nil).UnPack()
	return plainfb.NewUpdateDevicePlainResponse(), m.plainFailures[name]
}

func (m *fakeGateway) updateVlanDevice(
	req *vlanpb.UpdateDeviceVlanRequest,
) (*vlanpb.UpdateDeviceVlanResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.calls = append(m.calls, "vlan:"+req.GetName())
	m.vlan[req.GetName()] = req
	return &vlanpb.UpdateDeviceVlanResponse{}, m.vlanFailures[req.GetName()]
}

// recorded returns registrations and updates in arrival order.
func (m *fakeGateway) recorded() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]string{}, m.calls...)
}

// receivedPipeline returns the pipeline as last received, or nil.
func (m *fakeGateway) receivedPipeline(name string) *ynfb.Pipeline {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.pipelines[name]
}

// receivedPlainDevice returns the plain device bindings as last received,
// or nil.
func (m *fakeGateway) receivedPlainDevice(name string) *commonfb.DeviceT {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.plain[name]
}

// receivedVlanDevice returns the vlan device request as last received, or
// nil.
func (m *fakeGateway) receivedVlanDevice(name string) *vlanpb.UpdateDeviceVlanRequest {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.vlan[name]
}

// startFakeGateway serves a fake gateway on a loopback port until the test
// ends and returns it with a gateway config that reaches it.
func startFakeGateway(t *testing.T) (*fakeGateway, operator.GatewayConfig) {
	t.Helper()

	listener, err := net.Listen("tcp", "[::1]:0")
	require.NoError(t, err)

	gateway := &fakeGateway{
		pipelineFailures: map[string]error{},
		plainFailures:    map[string]error{},
		vlanFailures:     map[string]error{},
		pipelines:        map[string]*ynfb.Pipeline{},
		plain:            map[string]*commonfb.DeviceT{},
		vlan:             map[string]*vlanpb.UpdateDeviceVlanRequest{},
	}
	server := grpc.NewServer()
	ynfb.RegisterGatewayServer(server, gateway)
	ynfb.RegisterPipelineServiceServer(server, &fakePipelineService{gateway: gateway})
	plainfb.RegisterDevicePlainServiceServer(server, &fakePlainService{gateway: gateway})
	vlanpb.RegisterDeviceVlanServiceServer(server, &fakeVlanService{gateway: gateway})
	var workers errgroup.Group
	workers.Go(func() error {
		// A test that never reaches the gateway may stop it before it
		// serves.
		if err := server.Serve(listener); !errors.Is(err, grpc.ErrServerStopped) {
			return err
		}
		return nil
	})
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, workers.Wait())
	})

	return gateway, operator.GatewayConfig{
		Name:     "gw0",
		Endpoint: xcfg.MustNonEmptyString(listener.Addr().String()),
	}
}

// newGatewayActuator returns an actuator that reaches gateway until the test
// ends.
func newGatewayActuator(t *testing.T, cfg operator.GatewayConfig) *op.GatewayActuator {
	t.Helper()

	actuator, err := op.NewGatewayActuator(cfg, op.WithGatewayActuatorLog(zap.NewNop()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, actuator.Close()) })
	return actuator
}

// requestContext gives each synchronous test RPC its own bounded lifetime.
func requestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// Test_GatewayActuator_Apply_AppliesPipelinesPerDeviceOnceEach verifies that
// the device list is walked in order with each device preceded by exactly
// the pipelines it references that no earlier device pulled in.
func Test_GatewayActuator_Apply_AppliesPipelinesPerDeviceOnceEach(t *testing.T) {
	gateway, cfg := startFakeGateway(t)
	actuator := newGatewayActuator(t, cfg)

	state := &op.StateConfig{
		Pipelines: []op.PipelineConfig{
			{Name: "main", Functions: []string{"fn:decap", "fn:route"}},
			{Name: "extra", Functions: []string{}},
		},
		Devices: []op.DeviceConfig{
			{
				Kind:  op.DeviceKindPlain,
				Name:  "eth0",
				Input: []op.PipelineRefConfig{{Name: "main", Weight: 1}},
			},
			{
				Kind: op.DeviceKindVlan,
				Name: "eth0.100",
				VLAN: 100,
				Input: []op.PipelineRefConfig{
					{Name: "main", Weight: 1},
					{Name: "extra", Weight: 2},
				},
			},
		},
	}

	require.NoError(t, actuator.Apply(requestContext(t), state))
	require.Equal(t, []string{
		"pipeline:main",
		"plain:eth0",
		"pipeline:extra",
		"vlan:eth0.100",
	}, gateway.recorded())
}

// Test_GatewayActuator_Apply_SkipsUnlinkedPipelines verifies that a declared
// pipeline no device references is never pushed to the gateway.
func Test_GatewayActuator_Apply_SkipsUnlinkedPipelines(t *testing.T) {
	gateway, cfg := startFakeGateway(t)
	actuator := newGatewayActuator(t, cfg)

	state := &op.StateConfig{
		Pipelines: []op.PipelineConfig{
			{Name: "linked", Functions: []string{"fn:route"}},
			{Name: "orphan", Functions: []string{"fn:route"}},
		},
		Devices: []op.DeviceConfig{
			{
				Kind:  op.DeviceKindPlain,
				Name:  "eth0",
				Input: []op.PipelineRefConfig{{Name: "linked", Weight: 1}},
			},
		},
	}

	require.NoError(t, actuator.Apply(requestContext(t), state))
	require.Equal(t, []string{"pipeline:linked", "plain:eth0"}, gateway.recorded())
}

// Test_GatewayActuator_Apply_StopsAtFirstDeviceFailure verifies that a
// rejected device update aborts the walk: later devices and pipelines only
// they reference stay unsent.
func Test_GatewayActuator_Apply_StopsAtFirstDeviceFailure(t *testing.T) {
	gateway, cfg := startFakeGateway(t)
	gateway.plainFailures["eth0"] = status.Error(codes.Internal, "device rejected")
	actuator := newGatewayActuator(t, cfg)

	state := &op.StateConfig{
		Pipelines: []op.PipelineConfig{
			{Name: "main", Functions: []string{}},
			{Name: "extra", Functions: []string{}},
		},
		Devices: []op.DeviceConfig{
			{
				Kind:  op.DeviceKindPlain,
				Name:  "eth0",
				Input: []op.PipelineRefConfig{{Name: "main", Weight: 1}},
			},
			{
				Kind:  op.DeviceKindPlain,
				Name:  "eth1",
				Input: []op.PipelineRefConfig{{Name: "extra", Weight: 1}},
			},
		},
	}

	err := actuator.Apply(requestContext(t), state)
	require.ErrorContains(t, err, "gw0")
	require.ErrorContains(t, err, `update plain device "eth0"`)
	require.Equal(t, []string{"pipeline:main", "plain:eth0"}, gateway.recorded())
}

// Test_GatewayActuator_Apply_StopsAtPipelineFailure verifies that a rejected
// pipeline update aborts the walk before the device referencing it is sent.
func Test_GatewayActuator_Apply_StopsAtPipelineFailure(t *testing.T) {
	gateway, cfg := startFakeGateway(t)
	gateway.pipelineFailures["main"] = status.Error(codes.Internal, "pipeline rejected")
	actuator := newGatewayActuator(t, cfg)

	state := &op.StateConfig{
		Pipelines: []op.PipelineConfig{{Name: "main", Functions: []string{}}},
		Devices: []op.DeviceConfig{
			{
				Kind:  op.DeviceKindPlain,
				Name:  "eth0",
				Input: []op.PipelineRefConfig{{Name: "main", Weight: 1}},
			},
		},
	}

	err := actuator.Apply(requestContext(t), state)
	require.ErrorContains(t, err, `update pipeline "main"`)
	require.Equal(t, []string{"pipeline:main"}, gateway.recorded())
}

// Test_GatewayActuator_Apply_RejectsUndeclaredPipelineRef verifies that a
// device referencing a pipeline missing from the state fails the apply
// before any update is sent.
func Test_GatewayActuator_Apply_RejectsUndeclaredPipelineRef(t *testing.T) {
	gateway, cfg := startFakeGateway(t)
	actuator := newGatewayActuator(t, cfg)

	state := &op.StateConfig{
		Devices: []op.DeviceConfig{
			{
				Kind:  op.DeviceKindPlain,
				Name:  "eth0",
				Input: []op.PipelineRefConfig{{Name: "main", Weight: 1}},
			},
		},
	}

	err := actuator.Apply(requestContext(t), state)
	require.ErrorContains(t, err, `pipeline "main" is not declared`)
	require.Empty(t, gateway.recorded())
}

// Test_GatewayActuator_Apply_SendsConfiguredPayloads verifies that the wire
// requests carry the configured function list, pipeline weights and vlan id.
func Test_GatewayActuator_Apply_SendsConfiguredPayloads(t *testing.T) {
	gateway, cfg := startFakeGateway(t)
	actuator := newGatewayActuator(t, cfg)

	state := &op.StateConfig{
		Pipelines: []op.PipelineConfig{
			{Name: "main", Functions: []string{"fn:decap", "fn:route"}},
			{Name: "bypass", Functions: []string{}},
		},
		Devices: []op.DeviceConfig{
			{
				Kind:   op.DeviceKindPlain,
				Name:   "eth0",
				Input:  []op.PipelineRefConfig{{Name: "main", Weight: 1}},
				Output: []op.PipelineRefConfig{{Name: "bypass", Weight: 2}},
			},
			{
				Kind:   op.DeviceKindVlan,
				Name:   "eth0.100",
				VLAN:   100,
				Input:  []op.PipelineRefConfig{{Name: "main", Weight: 3}},
				Output: []op.PipelineRefConfig{{Name: "bypass", Weight: 4}},
			},
		},
	}

	require.NoError(t, actuator.Apply(requestContext(t), state))

	functions := []string{}
	pipeline := gateway.receivedPipeline("main")
	var function commonfb.FunctionId
	for idx := range pipeline.FunctionsLength() {
		pipeline.Functions(&function, idx)
		functions = append(functions, string(function.Name()))
	}
	require.Equal(t, []string{"fn:decap", "fn:route"}, functions)

	bindings := &commonfb.DeviceT{
		Input:  []*commonfb.DevicePipelineT{{Name: "main", Weight: 1}},
		Output: []*commonfb.DevicePipelineT{{Name: "bypass", Weight: 2}},
	}
	require.Equal(t, bindings, gateway.receivedPlainDevice("eth0"))

	vlanRequest := gateway.receivedVlanDevice("eth0.100")
	require.Equal(t, uint32(100), vlanRequest.GetVlan())
	require.Equal(t, &commonpb.Device{
		Input:  []*commonpb.DevicePipeline{{Name: "main", Weight: 3}},
		Output: []*commonpb.DevicePipeline{{Name: "bypass", Weight: 4}},
	}, vlanRequest.GetDevice())
}
