package l3boperator

import (
	"bytes"
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// AutoGrowOnce makes at most one resize request. A nil version and nil error
// mean no growth was needed. After an error start a fresh cycle, never replay O14.
func AutoGrowOnce(ctx context.Context, client pb.L3BServiceClient, name string, incarnation []byte, percent uint32) (*pb.AcceptedVersion, error) {
	return autoGrowOnce(ctx, client, &pb.ObjectRef{Name: name, Incarnation: incarnation}, nil, percent, nil, nil)
}

func autoGrowOnce(ctx context.Context, client pb.L3BServiceClient, ref *pb.ObjectRef, expected []byte, percent uint32, beforeResize func() error, afterResize func()) (*pb.AcceptedVersion, error) {
	if err := ref.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	name, incarnation := ref.Name, ref.Incarnation
	if percent == 0 || percent > 100 {
		return nil, status.Error(codes.InvalidArgument, "threshold must be 1..100 percent")
	}
	response, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{
		Name:        name,
		Incarnation: incarnation,
	})
	if err != nil {
		return nil, err
	}
	page := response.GetPage()
	if page.GetVs().GetName() != name || !bytes.Equal(page.GetVs().GetIncarnation(), incarnation) {
		return nil, status.Error(codes.Aborted, "VS identity changed")
	}
	runtime := page.GetVsState()
	// A retained incarnation reports cleanup without live capacity or a token.
	if runtime.GetCleanup().GetAvailability() == pb.Availability_AVAILABILITY_AVAILABLE {
		return nil, nil
	}
	if expected != nil && !bytes.Equal(expected, page.GetAcceptedToken()) {
		return nil, status.Error(codes.Aborted, "VS changed before growth")
	}
	front := runtime.GetFrontSlots()
	if front < 16 || front > 1<<30 || front&(front-1) != 0 || len(page.GetAcceptedToken()) == 0 {
		return nil, status.Error(codes.DataLoss, "invalid VS capacity or token")
	}
	if runtime.BackSlots != nil || front == 1<<30 ||
		runtime.GetCleanup().GetAvailability() != pb.Availability_AVAILABILITY_NOT_APPLICABLE {
		return nil, nil
	}
	if runtime.FrontOccupiedSlots == nil {
		return nil, status.Error(codes.Unavailable, "physical front occupancy missing")
	}
	if runtime.GetFrontOccupiedSlots() > front {
		return nil, status.Error(codes.DataLoss, "occupancy exceeds front capacity")
	}
	if uint64(runtime.GetFrontOccupiedSlots())*100 < uint64(front)*uint64(percent) {
		return nil, nil
	}
	body, err := growthExport(ctx, client, page)
	if err != nil {
		return nil, err
	}
	service, slots, states, err := pb.DecodeVirtualServiceExport(body)
	ceiling := service.GetMaxSessionSlots()
	if err != nil || service.GetName() != name || slots != front || ceiling < slots || ceiling > 1<<30 || ceiling&(ceiling-1) != 0 {
		return nil, status.Error(codes.DataLoss, "invalid VS export or ceiling")
	}
	target := 2 * front
	if target > ceiling {
		return nil, nil
	}
	if beforeResize != nil {
		if err := beforeResize(); err != nil {
			return nil, err
		}
	}
	result, err := client.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequest{
		Name:          name,
		ExpectedToken: page.GetAcceptedToken(),
		NewSlots:      &target,
	})
	if afterResize != nil {
		afterResize()
	}
	accepted := result.GetAccepted()
	if err == nil && accepted == nil {
		err = status.Error(codes.DataLoss, "missing resize version")
	}
	if err != nil {
		// A lost reply can leave the quorum scan holding a pre-growth token.
		switch status.Code(err) {
		case codes.Unavailable, codes.DeadlineExceeded, codes.Unknown, codes.DataLoss:
			current, version, failure := readExport(ctx, 1, func(cursor []byte) (*pb.SnapshotPage, error) {
				reply, failure := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name, Cursor: cursor})
				return reply.GetPage(), failure
			})
			if failure == nil && bytes.Equal(version.Incarnation, incarnation) && !bytes.Equal(version.Token, page.AcceptedToken) {
				expected, failure := pb.EncodeVirtualServiceExport(service, target, states)
				if failure == nil && bytes.Equal(expected, current) && ctx.Err() == nil {
					return version, nil
				}
			}
		}
		return nil, err
	}
	if accepted.Validate() != nil || !bytes.Equal(accepted.GetIncarnation(), incarnation) || bytes.Equal(accepted.GetToken(), page.GetAcceptedToken()) {
		return nil, status.Error(codes.DataLoss, "unconfirmed resize version")
	}
	return accepted, nil
}

func growthExport(ctx context.Context, client pb.L3BServiceClient, observed *pb.VsStatusPage) ([]byte, error) {
	body, _, err := readExport(ctx, 1, func(cursor []byte) (*pb.SnapshotPage, error) {
		response, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: observed.GetVs().GetName(), Cursor: cursor})
		if err != nil {
			return nil, err
		}
		page := response.GetPage()
		version := page.GetAccepted()
		if !bytes.Equal(version.GetIncarnation(), observed.GetVs().GetIncarnation()) || !bytes.Equal(version.GetToken(), observed.GetAcceptedToken()) {
			return nil, status.Error(codes.Aborted, "VS changed between status and export")
		}
		if len(cursor) == 0 && page.GetTotalBytes() > exportBudget(ctx) {
			return nil, status.Error(codes.ResourceExhausted, "VS export exceeds the configured byte limit")
		}
		return page, nil
	})
	if err == errIncomplete {
		return nil, status.Error(codes.DataLoss, "invalid VS export page")
	}
	return body, err
}
