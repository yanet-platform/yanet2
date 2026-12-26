package operator_test

import (
	"context"
	"errors"
	"maps"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
)

// fakeGateway accepts registrations, records pipeline updates as the module
// config stand-in, and holds functions the way the real gateway does.
type fakeGateway struct {
	ynfb.UnimplementedGatewayServer

	mu        sync.Mutex
	pipelines []*ynpb.UpdatePipelineRequest
	functions map[string]*ynfb.Function
}

func (m *fakeGateway) Register(
	ctx context.Context,
	req *ynfb.RegisterRequest,
) (*xgrpc.FlatBuffer[ynfb.RegisterResponse], error) {
	return ynfb.NewRegisterResponse(ynfb.RegistrationStatusREGISTRATION_STATUS_REGISTERED), nil
}

// pipelineServer records every pipeline update the fake gateway receives.
type pipelineServer struct {
	ynpb.UnimplementedPipelineServiceServer

	gateway *fakeGateway
}

func (m *pipelineServer) Update(
	ctx context.Context,
	req *ynpb.UpdatePipelineRequest,
) (*ynpb.UpdatePipelineResponse, error) {
	m.gateway.mu.Lock()
	defer m.gateway.mu.Unlock()
	m.gateway.pipelines = append(m.gateway.pipelines, proto.Clone(req).(*ynpb.UpdatePipelineRequest))
	return &ynpb.UpdatePipelineResponse{}, nil
}

// functionServer serves the functions the fake gateway holds.
type functionServer struct {
	ynfb.UnimplementedFunctionServiceServer

	gateway *fakeGateway
}

func (m *functionServer) Get(
	ctx context.Context,
	req *ynfb.GetFunctionRequest,
) (*xgrpc.FlatBuffer[ynfb.GetFunctionResponse], error) {
	m.gateway.mu.Lock()
	defer m.gateway.mu.Unlock()
	function, ok := m.gateway.functions[string(req.Id(nil).Name())]
	if !ok {
		return nil, status.Error(codes.NotFound, "no such function")
	}
	return xgrpc.WrapFlatBuffer[ynfb.GetFunctionResponse](function.Table().Bytes), nil
}

func (m *functionServer) Update(
	ctx context.Context,
	req *ynfb.UpdateFunctionRequest,
) (*xgrpc.FlatBuffer[ynfb.UpdateFunctionResponse], error) {
	m.gateway.mu.Lock()
	defer m.gateway.mu.Unlock()
	function := req.Function(nil)
	m.gateway.functions[string(function.Id(nil).Name())] = function
	return ynfb.NewUpdateFunctionResponse(), nil
}

// snapshot returns the pushed pipeline updates and functions under the lock.
func (m *fakeGateway) snapshot() ([]*ynpb.UpdatePipelineRequest, map[string]*ynfb.Function) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*ynpb.UpdatePipelineRequest(nil), m.pipelines...), maps.Clone(m.functions)
}

// startFakeGateway serves the fake on a loopback port until the test ends
// and returns its endpoint.
func startFakeGateway(t *testing.T) (*fakeGateway, string) {
	t.Helper()
	gateway := &fakeGateway{functions: map[string]*ynfb.Function{}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := grpc.NewServer()
	ynfb.RegisterGatewayServer(server, gateway)
	ynpb.RegisterPipelineServiceServer(server, &pipelineServer{gateway: gateway})
	ynfb.RegisterFunctionServiceServer(server, &functionServer{gateway: gateway})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	return gateway, listener.Addr().String()
}

// freeEndpoint reserves a loopback port and hands it back released, so the
// operator's own server can bind it and the test can dial it.
func freeEndpoint(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	endpoint := listener.Addr().String()
	require.NoError(t, listener.Close())
	return endpoint
}

// staticConfig builds an operator config for one gateway with a fast
// reconcile cadence.
func staticConfig(gateway, server string) operator.StaticConfig {
	return operator.StaticConfig{
		Server:   operator.GRPCServerConfig{Endpoint: xcfg.MustNonEmptyString(server)},
		Gateways: []operator.GatewayConfig{{Name: "gw0", Endpoint: xcfg.MustNonEmptyString(gateway)}},
		Register: operator.RegisterConfig{Interval: xcfg.MustNonZero(time.Second)},
		Reconcile: operator.ReconcileConfig{
			Interval:       xcfg.MustNonZero(20 * time.Millisecond),
			InitialBackoff: xcfg.MustNonZero(10 * time.Millisecond),
			MaxBackoff:     xcfg.MustNonZero(50 * time.Millisecond),
		},
	}
}

// pipelineTarget builds a target whose module config stand-in is a pipeline
// update, the one unary method the fake gateway records.
func pipelineTarget(function string) operator.StaticTarget {
	return operator.StaticTarget{
		Method: ynpb.PipelineService_Update_FullMethodName,
		Request: &ynpb.UpdatePipelineRequest{
			Pipeline: &ynpb.Pipeline{Id: &commonpb.PipelineId{Name: "main"}},
		},
		Function: &ynfb.FunctionT{
			Id: &commonfb.FunctionIdT{Name: function},
			Chains: []*ynfb.FunctionChainT{{
				Chain: &ynfb.ChainT{
					Name:    "default",
					Modules: []*commonfb.ModuleIdT{{Type: "forward", Name: "fwd0"}},
				},
				Weight: 1,
			}},
		},
	}
}

// Test_NewStaticModuleOperator_RejectsInvalidTargets verifies that every
// target defect is refused at construction, before any gateway is dialled.
func Test_NewStaticModuleOperator_RejectsInvalidTargets(t *testing.T) {
	cases := []struct {
		name    string
		targets []operator.StaticTarget
		wantErr string
	}{
		{
			name:    "no targets",
			targets: nil,
			wantErr: "at least one target",
		},
		{
			name: "prepared call and protobuf method",
			targets: []operator.StaticTarget{{
				Method: ynpb.PipelineService_Update_FullMethodName,
				Call:   func(context.Context, grpc.ClientConnInterface) error { return nil },
			}},
			wantErr: "prepared call conflicts",
		},
		{
			name:    "method without a slash",
			targets: []operator.StaticTarget{{Method: "controlplane.ynpb.v1.PipelineService.Update"}},
			wantErr: "package.Service/Method",
		},
		{
			name: "service not linked",
			targets: []operator.StaticTarget{{
				Method: "modules.lldp.controlplane.lldppb.v1.LLDPService/UpdateConfig",
			}},
			wantErr: "not linked into this binary",
		},
		{
			name:    "unknown method",
			targets: []operator.StaticTarget{{Method: "controlplane.ynpb.v1.PipelineService/Replace"}},
			wantErr: `has no method "Replace"`,
		},
		{
			name:    "streaming method",
			targets: []operator.StaticTarget{{Method: ringpb.RingService_ReadRecords_FullMethodName}},
			wantErr: "is streaming",
		},
		{
			name: "request of another type",
			targets: []operator.StaticTarget{{
				Method:  ynpb.PipelineService_Update_FullMethodName,
				Request: &ynpb.GetPipelineRequest{},
			}},
			wantErr: "takes controlplane.ynpb.v1.UpdatePipelineRequest, not " +
				"controlplane.ynpb.v1.GetPipelineRequest",
		},
		{
			name: "typed nil request",
			targets: []operator.StaticTarget{{
				Method:  ynpb.PipelineService_Update_FullMethodName,
				Request: (*ynpb.UpdatePipelineRequest)(nil),
			}},
			wantErr: "has no request",
		},
		{
			name: "function without a name",
			targets: func() []operator.StaticTarget {
				target := pipelineTarget("fn:one")
				target.Function.Id = nil
				return []operator.StaticTarget{target}
			}(),
			wantErr: "the function has no name",
		},
		{
			name: "function without chains",
			targets: func() []operator.StaticTarget {
				target := pipelineTarget("fn:one")
				target.Function.Chains = nil
				return []operator.StaticTarget{target}
			}(),
			wantErr: `function "fn:one" has no chains`,
		},
		{
			name:    "neither method nor function",
			targets: []operator.StaticTarget{{Name: "empty"}},
			wantErr: "neither a method nor a function",
		},
		{
			name:    "function declared twice",
			targets: []operator.StaticTarget{pipelineTarget("fn:one"), pipelineTarget("fn:one")},
			wantErr: `function "fn:one" is declared twice`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := staticConfig("[::1]:1", "[::1]:0")
			_, err := operator.NewStaticModuleOperator("test", cfg, tc.targets)

			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// Test_NewStaticModuleOperator_DetachesMessages verifies that a request or
// function mutated by the caller after construction is not what gets pushed.
func Test_NewStaticModuleOperator_DetachesMessages(t *testing.T) {
	target := pipelineTarget("fn:one")
	gateway, endpoint := startFakeGateway(t)
	op, err := operator.NewStaticModuleOperator(
		"test", staticConfig(endpoint, freeEndpoint(t)), []operator.StaticTarget{target},
	)
	require.NoError(t, err)
	target.Function.Chains[0].Weight = 7
	target.Request.(*ynpb.UpdatePipelineRequest).Pipeline.Id.Name = "mutated"

	pipelines, functions := runUntilPushed(t, op, gateway)

	var chain ynfb.FunctionChain
	require.True(t, functions["fn:one"].Chains(&chain, 0))
	require.Equal(t, uint64(1), chain.Weight())
	require.Equal(t, "main", pipelines[0].GetPipeline().GetId().GetName())
}

// Test_NewStaticModuleOperator_RejectsInvalidReload verifies that a polling
// worker cannot be started without a loader and a positive interval.
func Test_NewStaticModuleOperator_RejectsInvalidReload(t *testing.T) {
	load := func() ([]operator.StaticTarget, error) { return nil, nil }
	cases := []struct {
		name     string
		interval time.Duration
		load     func() ([]operator.StaticTarget, error)
	}{
		{name: "zero interval", load: load},
		{name: "negative interval", interval: -time.Second, load: load},
		{name: "missing loader", interval: time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := operator.NewStaticModuleOperator(
				"test", staticConfig("127.0.0.1:1", "127.0.0.1:0"), []operator.StaticTarget{pipelineTarget("fn:one")},
				operator.WithStaticReload(tc.interval, tc.load),
			)
			require.ErrorContains(t, err, "reload requires a positive interval and a loader")
		})
	}
}

// Test_StaticModuleOperator_ReloadRecoversAfterInvalidSnapshots verifies that
// source errors and invalid targets do not stop the worker or replace its state.
func Test_StaticModuleOperator_ReloadRecoversAfterInvalidSnapshots(t *testing.T) {
	gateway, endpoint := startFakeGateway(t)
	cfg := staticConfig(endpoint, freeEndpoint(t))
	cfg.Reconcile.Interval = xcfg.MustNonZero(time.Hour)
	updated := pipelineTarget("fn:one")
	updated.Request.(*ynpb.UpdatePipelineRequest).Pipeline.Id.Name = "updated"
	attempts := 0
	op, err := operator.NewStaticModuleOperator(
		"test", cfg, []operator.StaticTarget{pipelineTarget("fn:one")},
		operator.WithStaticReload(20*time.Millisecond, func() ([]operator.StaticTarget, error) {
			attempts++
			switch attempts {
			case 1:
				return nil, errors.New("source unavailable")
			case 2:
				return []operator.StaticTarget{{Name: "invalid"}}, nil
			case 3:
				return []operator.StaticTarget{updated}, nil
			default:
				return nil, nil
			}
		}),
	)
	require.NoError(t, err)

	pipelines, _ := runUntilPushed(t, op, gateway)
	require.Equal(t, "main", pipelines[0].GetPipeline().GetId().GetName())
	require.Equal(t, "updated", pipelines[len(pipelines)-1].GetPipeline().GetId().GetName())
}

// runUntilPushed runs the operator until the fake gateway holds the module
// config and the function, then stops it and returns what was pushed.
func runUntilPushed(
	t *testing.T,
	op operator.Runnable,
	gateway *fakeGateway,
) ([]*ynpb.UpdatePipelineRequest, map[string]*ynfb.Function) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return op.Run(ctx) })

	require.Eventually(t, func() bool {
		pipelines, functions := gateway.snapshot()
		return len(pipelines) >= 2 && len(functions) == 1
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
	err := group.Wait()
	require.True(t, err == nil || errors.Is(err, context.Canceled), "got %v", err)
	require.NoError(t, op.Close())

	return gateway.snapshot()
}

// Test_StaticModuleOperator_PushesConfigAndFunction verifies that every pass
// sends the request as given and the function reaches the gateway as declared.
func Test_StaticModuleOperator_PushesConfigAndFunction(t *testing.T) {
	gateway, endpoint := startFakeGateway(t)
	target := pipelineTarget("fn:one")
	op, err := operator.NewStaticModuleOperator(
		"test", staticConfig(endpoint, freeEndpoint(t)), []operator.StaticTarget{target},
	)
	require.NoError(t, err)

	pipelines, functions := runUntilPushed(t, op, gateway)

	for _, pushed := range pipelines {
		require.True(t, proto.Equal(target.Request, pushed), "got %v", pushed)
	}
	require.True(t, ynfb.NewFunctionUpdate(target.Function).Function(nil).Equal(functions["fn:one"]))
}

// Test_StaticModuleOperator_ReadinessUnderInstanceName verifies that readiness
// answers under the name-derived service and turns ready once a pass applied.
func Test_StaticModuleOperator_ReadinessUnderInstanceName(t *testing.T) {
	gateway, endpoint := startFakeGateway(t)
	server := freeEndpoint(t)
	op, err := operator.NewStaticModuleOperator(
		"forward", staticConfig(endpoint, server), []operator.StaticTarget{pipelineTarget("fn:one")},
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return op.Run(ctx) })
	require.Eventually(t, func() bool {
		pipelines, _ := gateway.snapshot()
		return len(pipelines) >= 1
	}, 5*time.Second, 10*time.Millisecond)

	conn, err := grpc.NewClient(server, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	service := operator.ReadinessServiceName("forward")
	require.Equal(t, "operators.forward.operatorfb.v1.ReadinessService", service)
	response := &readinessfb.ReadyResponse{}
	require.Eventually(t, func() bool {
		err := conn.Invoke(ctx, "/"+service+"/Ready", readinessfb.NewRequest(), response,
			grpc.CallContentSubtype(xgrpc.FlatBuffersName),
		)
		if err != nil {
			return false
		}
		for _, scope := range response.UnPack().Scopes {
			if scope.Name == "config:gw0" && scope.State == readinessfb.StateSTATE_READY {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "got %v", response)
	for _, scope := range response.UnPack().Scopes {
		interval := scope.ExpectedObservationInterval.AsDuration()
		require.Equal(t, 20*time.Millisecond, interval, scope.Name)
	}

	cancel()
	err = group.Wait()
	require.True(t, err == nil || errors.Is(err, context.Canceled), "got %v", err)
	require.NoError(t, op.Close())
}

// Test_NewStaticModuleOperator_AcceptsFunctionOnlyTarget verifies that a
// target may publish only a function, with no module config of its own.
func Test_NewStaticModuleOperator_AcceptsFunctionOnlyTarget(t *testing.T) {
	target := pipelineTarget("fn:one")
	target.Method = ""
	target.Request = nil

	op, err := operator.NewStaticModuleOperator(
		"forward",
		operator.StaticConfig{
			Server:   operator.GRPCServerConfig{Endpoint: xcfg.MustNonEmptyString("[::1]:0")},
			Gateways: []operator.GatewayConfig{{Name: "gw0", Endpoint: xcfg.MustNonEmptyString("[::1]:0")}},
			Register: operator.RegisterConfig{Interval: xcfg.MustNonZero(time.Second)},
			Reconcile: operator.ReconcileConfig{
				Interval:       xcfg.MustNonZero(time.Second),
				InitialBackoff: xcfg.MustNonZero(time.Millisecond),
				MaxBackoff:     xcfg.MustNonZero(time.Second),
			},
		},
		[]operator.StaticTarget{target},
	)
	require.NoError(t, err)
	require.NoError(t, op.Close())
}

// Test_NewMethodRequest_BuildsTypedRequest verifies that the spelled
// method yields an empty request of the method's own input type.
func Test_NewMethodRequest_BuildsTypedRequest(t *testing.T) {
	request, err := operator.NewMethodRequest(ynpb.PipelineService_Update_FullMethodName, nil)
	require.NoError(t, err)

	typed, ok := request.(*ynpb.UpdatePipelineRequest)
	require.True(t, ok, "got %T", request)
	require.True(t, proto.Equal(typed, &ynpb.UpdatePipelineRequest{}))
}

// Test_NewMethodRequest_RejectsUnlinkedService verifies that a method of a
// service this binary does not link is refused.
func Test_NewMethodRequest_RejectsUnlinkedService(t *testing.T) {
	_, err := operator.NewMethodRequest("modules.lldp.controlplane.lldppb.v1.LLDPService/UpdateConfig", nil)

	require.ErrorContains(t, err, "not linked into this binary")
}
