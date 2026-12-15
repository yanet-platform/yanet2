//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
)

// Test_Unrdup_EmptyProjection verifies that an empty live configuration
// keeps its revision and allows another name to publish services.
func Test_Unrdup_EmptyProjection(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"unrdup"}})
	owner, err := agent.Attach(dataplane.Instance(), "unrdup", 16<<20)
	require.NoError(t, err)
	service := unrdup.NewUnrdupService(unrdup.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	requests := []*pb.UpdateConfigRequest{
		{Name: "alpha", Config: &pb.Config{}},
		{Name: "beta", Config: budgetConfig(1)},
	}
	revisions := map[string][]byte{}
	for _, request := range requests {
		created, err := service.UpdateConfig(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, created.Revision, 32)
		revisions[request.Name] = created.Revision
	}

	for _, request := range requests {
		read, err := service.ShowConfig(t.Context(), &pb.ShowConfigRequest{Name: request.Name})
		require.NoError(t, err)
		require.Equal(t, revisions[request.Name], read.Revision)
		require.True(t, proto.Equal(request.Config, read.Config))
	}
}
