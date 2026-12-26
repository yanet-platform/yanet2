package yanetsnap_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// lazyInspect answers its first call later than any timeout a test asks
// for and the calls after it at once.
type lazyInspect struct {
	ynfb.UnimplementedInspectServiceServer
	delay time.Duration
	lazy  atomic.Bool
}

func (m *lazyInspect) Inspect(ctx context.Context, request *ynfb.InspectRequest) (*xgrpc.FlatBuffer[ynfb.InspectResponse], error) {
	// The handler of the call that outran the timeout is still running
	// when the next call arrives, so the flag is taken atomically.
	if !m.lazy.CompareAndSwap(true, false) {
		return xgrpc.WrapFlatBuffer[ynfb.InspectResponse](snaptest.Inspect(&ynfb.InspectResponseT{})), nil
	}
	select {
	case <-time.After(m.delay):
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	return xgrpc.WrapFlatBuffer[ynfb.InspectResponse](snaptest.Inspect(&ynfb.InspectResponseT{})), nil
}

// Test_Dial_BoundsEveryCallOnItsOwn verifies that the timeout of an
// endpoint bounds each call and never the run: a call that outruns it
// fails, and the call after it starts with the whole timeout again.
func Test_Dial_BoundsEveryCallOnItsOwn(t *testing.T) {
	inspect := &lazyInspect{delay: 2 * time.Second}
	inspect.lazy.Store(true)
	connection := dialServices(t, func(endpoint *yanetsnap.Endpoint) {
		endpoint.Timeout = 50 * time.Millisecond
	}, func(server *grpc.Server) {
		ynfb.RegisterInspectServiceServer(server, inspect)
	})
	runContext, cancel := yanetsnap.Endpoint{Timeout: 50 * time.Millisecond}.CallContext(t.Context())
	defer cancel()
	_, bounded := runContext.Deadline()
	require.False(t, bounded, "the run context has no deadline of its own")

	client := ynfb.NewInspectServiceClient(connection)
	_, first := client.Inspect(runContext, ynfb.NewInspectRequest())
	_, second := client.Inspect(runContext, ynfb.NewInspectRequest())

	require.Equal(t, codes.DeadlineExceeded, status.Code(first), "the first call outruns the timeout")
	require.NoError(t, second, "the second call is bounded on its own")
}
