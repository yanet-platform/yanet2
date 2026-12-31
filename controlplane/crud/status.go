package crud

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// PublishError maps a failed update of the named config to the gRPC
// status it reports.
//
// A status the mutation itself produced passes through. A config the
// dataplane refuses in its current state reports FailedPrecondition, one
// it has no room for reports ResourceExhausted, one refused as wrong in
// any state reports InvalidArgument, and anything else reports Internal.
func PublishError(name string, err error, invalid ...error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}

	return status.Errorf(PublishCode(err, invalid...), "failed to update config %q: %v", name, err)
}

// PublishCode classifies a configuration update failure, including input
// errors specific to the builder.
func PublishCode(err error, invalid ...error) codes.Code {
	switch {
	case errors.Is(err, cpconfig.ErrPrecondition):
		return codes.FailedPrecondition
	case errors.Is(err, shmalloc.ErrNoMemory):
		return codes.ResourceExhausted
	case errors.Is(err, cpconfig.ErrInvalidInput):
		return codes.InvalidArgument
	}
	for _, cause := range invalid {
		if errors.Is(err, cause) {
			return codes.InvalidArgument
		}
	}
	return codes.Internal
}

// ReadCode classifies a failed read of the published configuration.
//
// A counter query the reader refuses reports InvalidArgument.
// Publications that kept overtaking the read report Aborted, which a
// caller may retry. A read whose context ended reports Canceled or
// DeadlineExceeded. Anything else reports Internal.
func ReadCode(err error) codes.Code {
	switch {
	case errors.Is(err, zone.ErrInvalidQuery), errors.Is(err, zone.ErrInvalidTag):
		return codes.InvalidArgument
	case errors.Is(err, zone.ErrGenerationSuperseded):
		return codes.Aborted
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Code()
	}
	return codes.Internal
}
