package l3b_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
)

// Test_ReadAcceptedServicePolicy_NoAuthority verifies that missing evidence
// is unavailable, not mistaken for absence from a verified snapshot.
func Test_ReadAcceptedServicePolicy_NoAuthority(t *testing.T) {
	reader := &l3b.PublisherV2Authority{}
	for _, tc := range []struct {
		name string
		code codes.Code
	}{
		{"svc", codes.Unavailable},
		{"bad/name", codes.InvalidArgument},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			result, err := reader.ReadAcceptedServicePolicy(t.Context(), tc.name)
			require.Equal(t, tc.code, status.Code(err))
			require.Zero(t, result)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := reader.ReadAcceptedServicePolicy(ctx, "svc")
	require.Equal(t, codes.Canceled, status.Code(err))
	require.Zero(t, result)
}
