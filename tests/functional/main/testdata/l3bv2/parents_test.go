package guest_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// checkOperatorParents compares the same external instances before and after the operator restart.
func checkOperatorParents(t *testing.T, ctx context.Context, client pb.L3BServiceClient, step string) {
	t.Helper()
	const external, owned, live = "external-parent", "owned-parent", "l3b-svc"
	if step == "parents-before" {
		permit, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: external})
		require.NoError(t, err)
		_, err = client.CreateService(ctx, &pb.CreateServiceRequest{Name: external, PolicyRef: &pb.PolicyRef{Source: "guest", Key: "allow"}, Permit: permit.GetPermit()})
		require.NoError(t, err)
	}
	for _, name := range []string{owned, external, live} {
		var result *pb.GetServiceResponse
		var err error
		for {
			result, err = client.GetService(ctx, &pb.GetServiceRequest{Name: name})
			if name != owned || step == "parents-before" || ctx.Err() != nil ||
				(step == "parents-created" && status.Code(err) != codes.NotFound) || (step == "parents-removed" && err != nil) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if name == owned && step != "parents-created" {
			require.Equal(t, codes.NotFound, status.Code(err))
			continue
		}
		require.NoError(t, err)
		page := result.GetPage()
		require.True(t, page.GetComplete())
		require.NoError(t, page.Accepted.Validate())
		observed, err := pb.DecodeServiceExport(page.Chunk)
		require.NoError(t, err)
		require.Equal(t, name, observed)
		parent := &pb.ObjectRef{Name: name, Incarnation: page.Accepted.Incarnation}
		members, err := client.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: parent, Limit: 3})
		require.NoError(t, err)
		require.True(t, members.GetPage().GetComplete())
		if name == live {
			require.Len(t, members.Page.Members, 2)
			require.Equal(t, live, members.Page.Members[0].Name)
			require.Equal(t, "tcp6", members.Page.Members[1].Name)
		} else {
			require.Empty(t, members.Page.Members)
		}
		if name == owned {
			continue
		}
		identity, err := proto.Marshal(page.Accepted)
		require.NoError(t, err)
		for _, member := range members.Page.Members {
			identity = append(identity, member.Incarnation...)
		}
		path := "/run/l3b-parent-" + name
		if step == "parents-before" {
			require.NoError(t, os.WriteFile(path, identity, 0600))
		} else {
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, identity)
		}
	}
}
