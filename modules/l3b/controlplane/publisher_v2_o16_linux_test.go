package l3b_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
)

// Test_ReadAcceptedVirtualService_ReadBoundary verifies that cancellation and
// malformed names are rejected without reporting absence from a missing snapshot.
func Test_ReadAcceptedVirtualService_ReadBoundary(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reader := &l3b.PublisherV2Authority{}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		key  string
		code codes.Code
	}{
		{"detached authority", t.Context(), "vs", codes.Unavailable},
		{"name exceeds F01", t.Context(), strings.Repeat("a", 80), codes.InvalidArgument},
		{"canceled request", ctx, "vs", codes.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := reader.ReadAcceptedVirtualService(tc.ctx, tc.key)
			require.Equal(t, tc.code, status.Code(err))
			require.Zero(t, result)
		})
	}
}
