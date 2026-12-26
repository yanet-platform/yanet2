package identity

import (
	"bytes"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// CheckCreate checks a validated service against its parent and all selectors.
//
// The publisher supplies the parent looked up by exact name and all accepted
// selectors, including unlinked services. A nil inventory means unavailable.
func CheckCreate(service *pb.VirtualServiceT, parent *pb.ObjectRefT, selectors []*pb.VsKeyT) error {
	requested := service.Parent
	if parent == nil {
		return status.Error(codes.NotFound, "parent service not found")
	}
	if parent.Validate() != nil || parent.Name != requested.Name {
		return status.Error(codes.Unavailable, "inconsistent parent lookup")
	}
	if !bytes.Equal(requested.Incarnation, parent.Incarnation) {
		return status.Error(codes.Aborted, "stale parent incarnation")
	}
	if selectors == nil {
		return status.Error(codes.Unavailable, "selector inventory unavailable")
	}
	candidate := service.Key
	for _, current := range selectors {
		if current == nil || current.Validate() != nil {
			return status.Error(codes.Unavailable, "invalid accepted selector")
		}
		if bytes.Equal(candidate.Vip, current.Vip) &&
			(candidate.Protocol == nil || current.Protocol == nil || pb.Value(candidate.Protocol) == pb.Value(current.Protocol)) &&
			(candidate.Port == nil || current.Port == nil || pb.Value(candidate.Port) == pb.Value(current.Port)) {
			return status.Error(codes.InvalidArgument, "virtual service selectors overlap")
		}
	}
	return nil
}

// CheckReplacement checks a validated request against the current token and immutable fields.
func CheckReplacement(request *pb.UpdateVirtualServiceRequestT, current *pb.VirtualServiceT, token []byte) error {
	if current == nil {
		return status.Error(codes.NotFound, "virtual service not found")
	}
	next := request.Vs
	if current.Name != next.Name || current.Validate() != nil || len(token) == 0 || len(token) > 256 {
		return status.Error(codes.Unavailable, "inconsistent accepted virtual service")
	}
	if !bytes.Equal(request.ExpectedToken, token) {
		return status.Error(codes.Aborted, "stale virtual service token")
	}
	if !pb.Equal(next.Parent, current.Parent) || !pb.Equal(next.Key, current.Key) {
		return status.Error(codes.FailedPrecondition, "virtual service parent and selector are immutable")
	}
	return nil
}
