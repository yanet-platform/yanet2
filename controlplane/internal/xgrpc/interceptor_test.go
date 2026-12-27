package xgrpc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"

	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Test_AccessLogInterceptor_Request verifies that request fields appear in
// debug logs only when the request provides its own log representation.
func Test_AccessLogInterceptor_Request(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		request any
		want    map[string]any
	}{
		{
			name: "request with a log representation",
			request: zapcore.ObjectMarshalerFunc(func(encoder zapcore.ObjectEncoder) error {
				encoder.AddInt("rules_count", 42)
				return nil
			}),
			want: map[string]any{"rules_count": 42},
		},
		{
			name:    "request without a log representation",
			request: &ynfb.IntrospectTokenRequestT{Token: "private"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			interceptor := AccessLogInterceptor(zap.New(core))
			info := &grpc.UnaryServerInfo{FullMethod: "/test.Service/Method"}
			_, err := interceptor(t.Context(), tc.request, info, func(ctx context.Context, request any) (any, error) {
				return nil, nil
			})
			require.NoError(t, err)

			entries := logs.FilterMessage("started gRPC execution").All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			require.Equal(t, info.FullMethod, fields["method"])
			if tc.want == nil {
				require.NotContains(t, fields, "request")
			} else {
				require.Equal(t, tc.want, fields["request"])
			}
		})
	}
}
