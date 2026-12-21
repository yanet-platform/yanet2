//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"context"
	"crypto/tls"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_Gateway_L3BRecoveryPrecedence checks that recovery failure precedes
// request validation for both local and built-in Gateway calls.
func Test_Gateway_L3BRecoveryPrecedence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
	config.InstanceID = xcfg.NewRequired(uint32(0))
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(cpconfig.WithDelivery(dataplane.Deliver)))
	require.NoError(t, err)
	dataplane.BindModule(t, module)
	owner := module.NativeAgent()
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, nil, cpconfig.WithDelivery(dataplane.Deliver)))
	original := module.Publisher()
	grant, err := original.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "parent"})
	require.NoError(t, err)
	_, err = original.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: grant.Permit})
	require.NoError(t, err)
	publisher := func() *l3b.ModulePublisher {
		// Only the recovery pass sees the incomplete identity. Restore it before serving.
		generation, err := owner.Instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
		entries := generation.Objects()
		require.Len(t, entries, 1)
		entry := entries[0]
		record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
		saved := record.Incarnation
		defer func() { record.Incarnation = saved }()
		record.Incarnation = [32]byte{}
		rejected, err := l3b.NewL3BModule(config)
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.ErrorContains(t, err, "incomplete inventory")
		require.Nil(t, rejected)
		return l3b.NewModulePublisher(owner, cpconfig.WithDelivery(dataplane.Deliver))
	}()
	_, err = original.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "after-rejection"})
	require.NoError(t, err)
	authority := tlscert.NewCA(t)
	settings := gateway.DefaultConfig()
	settings.Auth = newX509AuthConfig(t, authority)
	address := startX509Gateway(t, authority, settings, gateway.WithService(recoveryService{l3b.NewServiceV2(publisher)}))
	connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs:      authority.Pool(),
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{authority.IssueClient(t, "route-operator").Certificate},
	})))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := registeredL3BClient(t, connection)
	for _, tc := range []struct {
		name    string
		request *pb.ListVirtualServicesRequest
	}{
		{"valid", &pb.ListVirtualServicesRequest{}},
		{"server_limit", &pb.ListVirtualServicesRequest{Limit: 1001}},
		{"missing_incarnation", &pb.ListVirtualServicesRequest{Parent: &pb.ObjectRef{Name: "parent"}}},
		{"oversized_cursor", &pb.ListVirtualServicesRequest{Cursor: make([]byte, 1025)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, directErr := publisher.ListVirtualServices(ctx, tc.request)
			remote, gatewayErr := client.ListVirtualServices(ctx, tc.request)
			t.Logf("direct=%s gateway=%s", status.Code(directErr), status.Code(gatewayErr))
			require.Nil(t, local)
			require.Nil(t, remote)
			require.Equal(t, codes.Unavailable, status.Code(directErr))
			require.Equal(t, codes.Unavailable, status.Code(gatewayErr), "%v", gatewayErr)
		})
	}
}

type recoveryService struct{ *l3b.ServiceV2 }

func (recoveryService) Endpoint() string { return "" }
