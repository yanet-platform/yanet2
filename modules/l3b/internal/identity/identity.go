package identity

import (
	"bytes"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// CheckCreate checks a validated service against its parent and all selectors.
//
// The publisher supplies the parent looked up by exact name and all accepted
// selectors, including unlinked services. A nil inventory means unavailable.
func CheckCreate(service *l3bpb.VirtualService, parent *l3bpb.ObjectRef, selectors []*l3bpb.VsKey) error {
	requested := service.GetParent()
	if parent == nil {
		return status.Error(codes.NotFound, "parent service not found")
	}
	if parent.Validate() != nil || parent.GetName() != requested.GetName() {
		return status.Error(codes.Unavailable, "inconsistent parent lookup")
	}
	if !bytes.Equal(requested.GetIncarnation(), parent.GetIncarnation()) {
		return status.Error(codes.Aborted, "stale parent incarnation")
	}
	if selectors == nil {
		return status.Error(codes.Unavailable, "selector inventory unavailable")
	}
	candidate := service.GetKey()
	for _, current := range selectors {
		if current == nil || current.Validate() != nil {
			return status.Error(codes.Unavailable, "invalid accepted selector")
		}
		if bytes.Equal(candidate.GetVip(), current.GetVip()) &&
			(candidate.Protocol == nil || current.Protocol == nil || candidate.GetProtocol() == current.GetProtocol()) &&
			(candidate.Port == nil || current.Port == nil || candidate.GetPort() == current.GetPort()) {
			return status.Error(codes.InvalidArgument, "virtual service selectors overlap")
		}
	}
	return nil
}

// CheckReplacement checks a validated request against the current token and immutable fields.
func CheckReplacement(request *l3bpb.UpdateVirtualServiceRequest, current *l3bpb.VirtualService, token []byte) error {
	if current == nil {
		return status.Error(codes.NotFound, "virtual service not found")
	}
	next := request.GetVs()
	if current.GetName() != next.GetName() || current.Validate() != nil || len(token) == 0 || len(token) > 256 {
		return status.Error(codes.Unavailable, "inconsistent accepted virtual service")
	}
	if !bytes.Equal(request.GetExpectedToken(), token) {
		return status.Error(codes.Aborted, "stale virtual service token")
	}
	if !proto.Equal(next.GetParent(), current.GetParent()) || !proto.Equal(next.GetKey(), current.GetKey()) {
		return status.Error(codes.FailedPrecondition, "virtual service parent and selector are immutable")
	}
	return nil
}
