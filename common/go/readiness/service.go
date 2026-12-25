package readiness

import (
	"context"

	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
)

// Service exposes a tracker under the gateway or operator service name.
type Service struct {
	tracker *Tracker
}

func NewService(tracker *Tracker) *Service {
	return &Service{tracker: tracker}
}

func (m *Service) Ready(
	ctx context.Context,
	request *readinessfb.ReadyRequest,
) (*xgrpc.FlatBuffer[readinessfb.ReadyResponse], error) {
	return m.tracker.Ready(request.UnPack().Scopes...).Encode()
}

func (m *Service) Watch(
	request *readinessfb.ReadyRequest,
	stream grpc.ServerStreamingServer[xgrpc.FlatBuffer[readinessfb.ReadyResponse]],
) error {
	return m.tracker.Watch(stream.Context(), request.UnPack().Scopes, func(response *readinessfb.ReadyResponseT) error {
		message, err := response.Encode()
		if err != nil {
			return err
		}
		return stream.Send(message)
	})
}
