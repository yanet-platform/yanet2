package l3boperator

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// ServiceRemoval is a decision from a complete parent inventory and a trusted
// ownership record. The VIP-only services.yaml cannot supply either fact.
type ServiceRemoval struct {
	Name    string
	Owner   uint64
	Version uint64
	Digest  [32]byte
	Owned   *pb.AcceptedVersion
}

// DeleteEmptyOwnedService requires a serialized writer. The current callback
// revalidates the full snapshot, absence of Name and ownership before each write.
func DeleteEmptyOwnedService(ctx context.Context, client pb.L3BServiceClient, decision ServiceRemoval, current func(ServiceRemoval) bool) error {
	if err := checkEmptyOwnedService(ctx, client, decision, current); err != nil {
		return err
	}
	_, err := client.DeleteService(ctx, &pb.DeleteServiceRequest{Name: decision.Name, ExpectedToken: decision.Owned.Token})
	return err
}

func acceptedParent(ctx context.Context, client pb.L3BServiceClient, name string) (*pb.AcceptedVersion, error) {
	body, version, err := acceptedPages(ctx, func(cursor []byte) (*pb.SnapshotPage, error) {
		var trailer metadata.MD
		result, err := client.GetService(ctx, &pb.GetServiceRequest{Name: name, Cursor: cursor}, grpc.Trailer(&trailer))
		return result.GetPage(), inventoryReadError(err, trailer)
	})
	if err != nil {
		return nil, err
	}
	if observed, err := pb.DecodeServiceExport(body); err != nil || observed != name {
		return nil, errIncomplete
	}
	return version, nil
}

func checkEmptyOwnedService(ctx context.Context, client pb.L3BServiceClient, decision ServiceRemoval, current func(ServiceRemoval) bool) error {
	if decision.Owner == 0 || decision.Version == 0 || !serviceName.MatchString(decision.Name) ||
		decision.Owned == nil || decision.Owned.Validate() != nil || current == nil || !current(decision) {
		return errIncomplete
	}
	version, err := acceptedParent(ctx, client, decision.Name)
	if err != nil {
		return err
	}
	if !proto.Equal(version, decision.Owned) {
		return errIncomplete
	}
	// One member suffices to refuse. An incomplete empty page proves nothing.
	parent := &pb.ObjectRef{Name: decision.Name, Incarnation: version.Incarnation}
	result, err := client.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{
		Parent: parent,
		Limit:  1,
	})
	if err != nil {
		return err
	}
	page := result.GetPage()
	if !proto.Equal(page.GetScope(), &pb.ListScope{Service: parent}) {
		return errIncomplete
	}
	if len(page.GetMembers()) != 0 {
		return status.Error(codes.FailedPrecondition, "service still has members")
	}
	if !page.GetEnd().GetComplete() || len(page.GetEnd().GetNextCursor()) != 0 || !current(decision) || ctx.Err() != nil {
		return errIncomplete
	}
	return nil
}
