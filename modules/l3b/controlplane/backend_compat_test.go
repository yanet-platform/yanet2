//go:build cgo

package l3b_test

import (
	"math"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// Test_Parity_SessionCapacity keeps the C admission boundary as a reference.
func Test_Parity_SessionCapacity(t *testing.T) {
	for _, tc := range []struct {
		name string
		size uint32
		want syscall.Errno
	}{
		{"default", 0, syscall.ENOMEM},
		{"minimum positive", 1, syscall.ENOMEM},
		{"minimum native size", 16, syscall.ENOMEM},
		{"non power of two", 1000, syscall.ENOMEM},
		{"maximum admitted", l3bpb.MaxSessionIndexSize, syscall.ENOMEM},
		{"above maximum", l3bpb.MaxSessionIndexSize + 1, syscall.EINVAL},
		{"maximum uint32", math.MaxUint32, syscall.EINVAL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, testutils.SessionCapacityErrno(tc.size))
			err := (&l3bpb.CreateServiceRequest{Service: &l3bpb.VirtualService{Name: "vs0", SessionIndexSize: tc.size}}).Validate()
			if tc.want == syscall.ENOMEM {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
