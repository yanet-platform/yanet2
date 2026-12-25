package gateway_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/readiness"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	pipelinefb "github.com/yanet-platform/yanet2/operators/pipeline/operatorfb/v1"
	routefb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

const testGatewayReadinessScope = "gateway"

func newTestTracker() *readiness.Tracker {
	return readiness.NewTracker(
		[]readiness.ScopeSpec{{Name: testGatewayReadinessScope}},
		readiness.WithDrainLatch(),
		readiness.WithLog(zap.NewNop()),
	)
}

func TestReadinessTracker_InitialState(t *testing.T) {
	tracker := newTestTracker()

	resp := tracker.Ready()
	require.Len(t, resp.Scopes, 1)

	scope := resp.Scopes[0]
	require.Equal(t, testGatewayReadinessScope, scope.Name)
	require.Equal(t, readinessfb.StateSTATE_UNKNOWN, scope.State)
	require.Nil(t, scope.ObservedAt)
	require.Nil(t, scope.LastTransitionTime)
}

func TestReadinessTracker_AfterReady(t *testing.T) {
	tracker := newTestTracker()
	tracker.Set(testGatewayReadinessScope, readinessfb.StateSTATE_READY)

	resp := tracker.Ready()
	require.Len(t, resp.Scopes, 1)

	scope := resp.Scopes[0]
	require.Equal(t, readinessfb.StateSTATE_READY, scope.State)
	require.NotNil(t, scope.ObservedAt)
	require.NotNil(t, scope.LastTransitionTime)
	require.Empty(t, scope.Reasons)
}

func TestReadinessTracker_AfterDrain(t *testing.T) {
	tracker := newTestTracker()
	tracker.Set(testGatewayReadinessScope, readinessfb.StateSTATE_READY)
	tracker.Drain()

	resp := tracker.Ready()
	require.Len(t, resp.Scopes, 1)

	scope := resp.Scopes[0]
	require.Equal(t, readinessfb.StateSTATE_NOT_READY, scope.State)
	require.Len(t, scope.Reasons, 1)
	require.Equal(t, "SHUTTING_DOWN", scope.Reasons[0].Code)
	require.NotNil(t, scope.ObservedAt)
	require.NotNil(t, scope.LastTransitionTime)
}

func TestReadinessTracker_SnapshotFilter(t *testing.T) {
	tests := []struct {
		name        string
		filter      []string
		wantScopes  int
		wantGateway bool
	}{
		{
			name:        "empty filter returns gateway scope",
			filter:      nil,
			wantScopes:  1,
			wantGateway: true,
		},
		{
			name:        "explicit gateway filter returns gateway scope",
			filter:      []string{testGatewayReadinessScope},
			wantScopes:  1,
			wantGateway: true,
		},
		{
			name:       "unrelated filter returns empty scopes",
			filter:     []string{"other"},
			wantScopes: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tracker := newTestTracker()
			tracker.Set(testGatewayReadinessScope, readinessfb.StateSTATE_READY)

			resp := tracker.Ready(tc.filter...)
			require.Len(t, resp.Scopes, tc.wantScopes)

			if tc.wantGateway {
				require.Equal(t, testGatewayReadinessScope, resp.Scopes[0].Name)
			}
		})
	}
}

func TestReadinessTracker_ReadyAfterDrainIsNoop(t *testing.T) {
	tracker := newTestTracker()
	tracker.Set(testGatewayReadinessScope, readinessfb.StateSTATE_READY)
	tracker.Drain()
	tracker.Set(testGatewayReadinessScope, readinessfb.StateSTATE_READY)

	resp := tracker.Ready()
	require.Len(t, resp.Scopes, 1)

	scope := resp.Scopes[0]
	require.Equal(t, readinessfb.StateSTATE_NOT_READY, scope.State)
	require.Len(t, scope.Reasons, 1)
	require.Equal(t, "SHUTTING_DOWN", scope.Reasons[0].Code)
}

type readinessLatchService struct{}

func (m *readinessLatchService) Name() string {
	return "readiness-latch-service"
}

func (m *readinessLatchService) Endpoint() string {
	return ""
}

func (m *readinessLatchService) ServicesNames() []string {
	return []string{"test.ReadinessLatchService"}
}

func (m *readinessLatchService) RegisterService(_ *grpc.Server) {}

// verifies that shutdown drain blocks late readiness while the gateway's
// set-once scope declares no freshness contract.
func Test_GatewayRun_ReadinessDrainLatchesLateReady(t *testing.T) {
	t.Parallel()

	core, observed := observer.New(zap.InfoLevel)
	readyLogEntered := make(chan struct{})
	releaseReadyLog := make(chan struct{})
	var readyLogOnce sync.Once
	var releaseReadyLogOnce sync.Once
	releaseReadyLogFunc := func() {
		releaseReadyLogOnce.Do(func() { close(releaseReadyLog) })
	}
	t.Cleanup(releaseReadyLogFunc)
	log := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if entry.Message == "all built-in modules ready" {
			readyLogOnce.Do(func() { close(readyLogEntered) })
			<-releaseReadyLog
		}
		return nil
	}))

	listener := NewTestListener(t)
	service := &readinessLatchService{}
	gw, err := gateway.NewGateway(
		gateway.DefaultConfig(),
		gateway.WithLog(log),
		gateway.WithListener(listener),
		gateway.WithService(service),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		releaseReadyLogFunc()
		_ = group.Wait()
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := ynpb.NewGatewayClient(conn)
	require.Eventually(t, func() bool {
		response, listErr := client.ListServices(t.Context(), &ynpb.ListServicesRequest{})
		if listErr != nil {
			return false
		}
		for _, entry := range response.GetServices() {
			if entry.GetBackend().GetName() == "test.ReadinessLatchService" {
				return true
			}
		}
		return false
	}, 5*time.Second, 50*time.Millisecond, "service runner did not register")

	select {
	case <-readyLogEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("gateway readiness publication did not reach the log hook")
	}

	watchCtx, watchCancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(watchCancel)
	stream := watchUntilOpen(t, watchCtx, ynfb.NewReadinessServiceClient(conn))

	cancel()
	response, err := stream.Recv()
	require.NoError(t, err)
	scopes := response.UnPack().Scopes
	require.Len(t, scopes, 1)
	scope := scopes[0]
	require.Nil(t, scope.ExpectedObservationInterval)
	require.Equal(t, readinessfb.StateSTATE_NOT_READY, scope.State)
	require.Equal(t, "SHUTTING_DOWN", scope.Reasons[0].Code)

	releaseReadyLogFunc()
	watchCancel()
	require.NoError(t, group.Wait())

	transitions := observed.FilterMessage("readiness scope transitioned").All()
	require.Len(t, transitions, 1, "late READY must not produce a post-drain transition")
	fields := transitions[0].ContextMap()
	require.Equal(t, readinessfb.StateSTATE_NOT_READY.String(), fields["to"])
	require.Equal(t, "SHUTTING_DOWN", fields["reason"])
}

// Test_Gateway_Readiness_RegisteredOperators verifies that each operator's
// generated client can probe and watch its own dynamically registered scopes.
func Test_Gateway_Readiness_RegisteredOperators(t *testing.T) {
	t.Parallel()

	listener := NewTestListener(t)
	runGateway(t, gateway.DefaultConfig(), gateway.WithListener(listener))
	connection := dialGateway(t, listener.Addr().String(), insecure.NewCredentials())
	registry := ynpb.NewGatewayClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	type readinessClient interface {
		Ready(context.Context, *xgrpc.FlatBuffer[readinessfb.ReadyRequest], ...grpc.CallOption) (*readinessfb.ReadyResponse, error)
		Watch(context.Context, *xgrpc.FlatBuffer[readinessfb.ReadyRequest], ...grpc.CallOption) (grpc.ServerStreamingClient[readinessfb.ReadyResponse], error)
	}

	for _, tc := range []struct {
		name   string
		client readinessClient
	}{
		{name: "pipeline", client: pipelinefb.NewReadinessServiceClient(connection)},
		{name: "route", client: routefb.NewReadinessServiceClient(connection)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const interval = 3*time.Second + 123*time.Nanosecond
			tracker := readiness.NewTracker([]readiness.ScopeSpec{
				{Name: "selected", ExpectedObservationInterval: interval},
				{Name: "other"},
			})
			backend := NewTestListener(t)
			server, names := operator.NewGRPCServer(operator.GRPCServerConfig{}, []operator.ServiceRegistrar{
				operator.NewReadinessServiceRegistrar(tc.name, tracker),
			})
			backendContext, stopBackend := context.WithCancel(ctx)
			var group errgroup.Group
			group.Go(func() error { return server.Run(backendContext, backend) })
			t.Cleanup(func() {
				stopBackend()
				require.NoError(t, group.Wait())
			})
			_, err := registry.Register(ctx, &ynpb.RegisterRequest{
				Backend: &ynpb.BackendDesc{Name: names[0], Endpoint: backend.Addr().String()},
			}, grpc.WaitForReady(true))
			require.NoError(t, err)

			request := readinessfb.NewRequest("selected", "missing", "selected")
			response, err := tc.client.Ready(ctx, request)
			require.NoError(t, err)
			require.Equal(t, 1, response.ScopesLength())
			initial := response.UnPack().Scopes[0]
			require.Equal(t, "selected", initial.Name)
			require.Equal(t, readinessfb.StateSTATE_UNKNOWN, initial.State)
			require.Nil(t, initial.ObservedAt)
			require.Nil(t, initial.LastTransitionTime)
			require.Equal(t, interval, initial.ExpectedObservationInterval.AsDuration())

			watchContext, stopWatch := context.WithCancel(ctx)
			defer stopWatch()
			stream, err := tc.client.Watch(watchContext, request)
			require.NoError(t, err)
			snapshot, err := stream.Recv()
			require.NoError(t, err)
			require.Equal(t, response.UnPack(), snapshot.UnPack())

			tracker.Set("other", readinessfb.StateSTATE_READY)
			tracker.SetWithReason("selected", readinessfb.StateSTATE_NOT_READY, &readinessfb.ReasonT{Code: "SYNCING"})
			delta, err := stream.Recv()
			require.NoError(t, err)
			require.Equal(t, 1, delta.ScopesLength())
			scope := delta.UnPack().Scopes[0]
			require.Equal(t, "selected", scope.Name)
			require.Equal(t, readinessfb.StateSTATE_NOT_READY, scope.State)
			require.Equal(t, []*readinessfb.ReasonT{{Code: "SYNCING"}}, scope.Reasons)
			require.NotNil(t, scope.ObservedAt)
			require.Equal(t, scope.ObservedAt, scope.LastTransitionTime)

			stopWatch()
			_, err = stream.Recv()
			require.Equal(t, codes.Canceled, status.Code(err))
			require.Equal(t, initial, snapshot.UnPack().Scopes[0])
		})
	}
}
