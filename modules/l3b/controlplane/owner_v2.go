package l3b

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

const (
	serviceWriter = "l3b-operator"
	policyWriter  = "acl-operator"
)

// AcceptAuthenticatedOwner limits forwarded identities to writers and configured checkers.
func (m *L3BModule) AcceptAuthenticatedOwner(user string) bool {
	for _, principal := range m.healthOwners {
		if user == principal {
			return true
		}
	}
	return user == serviceWriter || user == policyWriter
}

// The dedicated in-process Gateway connection replaces all client-supplied identities.
func (m *L3BModule) UnaryServerInterceptors() []grpc.UnaryServerInterceptor {
	return []grpc.UnaryServerInterceptor{m.admitWriter}
}

func (m *L3BModule) admitWriter(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	owner := ""
	switch r := request.(type) {
	case *pb.OpenHealthStreamRequest:
		owner = m.healthOwners[string(r.GetAssignmentId())]
	case interface{ GetContext() *pb.HealthContext }:
		owner = m.healthOwners[string(r.GetContext().GetAssignmentId())]
	case *pb.PrepareCreateRequest:
		if r.GetKind() != pb.Kind_KIND_SERVICE {
			return handler(ctx, request)
		}
		owner = serviceWriter
	case *pb.CreateServiceRequest, *pb.UpdateServiceRequest, *pb.DeleteServiceRequest:
		owner = serviceWriter
	case *pb.ApplyServicePolicyRequest:
		owner = policyWriter
	default:
		return handler(ctx, request)
	}
	if owner == "" {
		return nil, status.Error(codes.PermissionDenied, "unknown health assignment")
	}
	users := metadata.ValueFromIncomingContext(ctx, "x-yanet-authenticated-owner")
	if len(users) != 1 || users[0] != owner {
		return nil, status.Error(codes.PermissionDenied, "wrong writer")
	}
	return handler(ctx, request)
}
