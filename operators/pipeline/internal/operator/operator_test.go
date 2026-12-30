package operator_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	op "github.com/yanet-platform/yanet2/operators/pipeline/internal/operator"
	operatorfb "github.com/yanet-platform/yanet2/operators/pipeline/operatorfb/v1"
)

func (m *fakeGateway) Register(
	ctx context.Context,
	request *ynfb.RegisterRequest,
) (*xgrpc.FlatBuffer[ynfb.RegisterResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, "register:"+string(request.Backend(nil).Name()))
	return ynfb.NewRegisterResponse(ynfb.RegistrationStatusREGISTRATION_STATUS_REGISTERED), nil
}

// Test_Operator_Registration verifies that the name advertised to the gateway
// identifies a service with no intent methods, even with no configured devices.
func Test_Operator_Registration(t *testing.T) {
	const service = "operators.pipeline.operatorfb.v1.PipelineOperatorService"
	server := grpc.NewServer()
	t.Cleanup(server.Stop)
	require.Equal(t, service, operatorfb.RegisterPipelineOperatorServiceServer(server))
	info, ok := server.GetServiceInfo()[service]
	require.True(t, ok)
	require.Empty(t, info.Methods)

	gateway, endpoint := startFakeGateway(t)
	config := op.DefaultConfig()
	config.Server.Endpoint = xcfg.MustNonEmptyString("127.0.0.1:0")
	config.Gateways = []operator.GatewayConfig{endpoint}
	app, err := op.NewOperator(config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, app.Close()) })

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return app.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.ErrorIs(t, group.Wait(), context.Canceled)
	})
	require.Eventually(t, func() bool {
		return slices.Contains(gateway.recorded(), "register:"+service)
	}, 5*time.Second, 10*time.Millisecond)
}
