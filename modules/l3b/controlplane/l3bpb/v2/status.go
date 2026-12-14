package l3bpb

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrPublicationChanged identifies a status page discarded during a concurrent publication.
var ErrPublicationChanged = status.Error(codes.Unavailable, "publication changed during observation")
