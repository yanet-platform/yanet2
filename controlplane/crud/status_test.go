package crud_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_PublishError_MapsFailures verifies that each failed update kind
// reports its own gRPC status and that a status the mutation produced
// passes through.
func Test_PublishError_MapsFailures(t *testing.T) {
	invalid := errors.New("invalid rule")
	cases := []struct {
		name string
		err  error
		code codes.Code
	}{
		{name: "status from the mutation", err: status.Error(codes.InvalidArgument, "bad prefix"), code: codes.InvalidArgument},
		{name: "dataplane refusal", err: cpconfig.ErrSupersededOwner, code: codes.FailedPrecondition},
		{name: "repeated update", err: cpconfig.ErrRepeated, code: codes.FailedPrecondition},
		{name: "missing object", err: cpconfig.ErrMissingObject, code: codes.FailedPrecondition},
		{name: "missing module", err: cpconfig.ErrMissingModule, code: codes.FailedPrecondition},
		{name: "missing function", err: cpconfig.ErrMissingFunction, code: codes.FailedPrecondition},
		{name: "missing pipeline", err: cpconfig.ErrMissingPipeline, code: codes.FailedPrecondition},
		{name: "topology device", err: cpconfig.ErrTopologyDevice, code: codes.FailedPrecondition},
		{name: "invalid weight", err: cpconfig.ErrInvalidWeight, code: codes.InvalidArgument},
		{name: "absent on update", err: cpconfig.ErrNotFound, code: codes.Internal},
		{name: "linked object", err: cpconfig.ErrObjectLinked, code: codes.Internal},
		{name: "refused free", err: cpconfig.ErrStillReferenced, code: codes.Internal},
		{name: "no room left", err: shmalloc.ErrNoMemory, code: codes.ResourceExhausted},
		{name: "refused input", err: cpconfig.ErrInvalidName, code: codes.InvalidArgument},
		{name: "module validation", err: invalid, code: codes.InvalidArgument},
		{name: "anything else", err: errors.New("boom"), code: codes.Internal},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("module wan: %w", tc.err)
			result := crud.PublishError("wan", err, invalid)
			require.Equal(t, tc.code, status.Code(result))
			require.Contains(t, result.Error(), err.Error())
		})
	}
}

// Test_ReadCode_ClassifiesFailedReads verifies that the code of a failed
// read tells a query to correct, a read to repeat and one its caller ended
// from other failures.
func Test_ReadCode_ClassifiesFailedReads(t *testing.T) {
	for err, want := range map[error]codes.Code{
		zone.ErrInvalidQuery:         codes.InvalidArgument,
		zone.ErrInvalidTag:           codes.InvalidArgument,
		zone.ErrGenerationSuperseded: codes.Aborted,
		context.Canceled:             codes.Canceled,
		context.DeadlineExceeded:     codes.DeadlineExceeded,
		errors.New("pin refused"):    codes.Internal,
	} {
		require.Equal(t, want, crud.ReadCode(fmt.Errorf("read counters: %w", err)), err)
	}
}
