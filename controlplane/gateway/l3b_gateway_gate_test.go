//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"context"
	"crypto/tls"
	"path/filepath"
	"testing"
	"time"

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
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// Test_Gateway_L3BClosedPublisherPrecedence checks that publisher closure precedes
// request validation for both local and built-in Gateway calls.
func Test_Gateway_L3BClosedPublisherPrecedence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{"l3b"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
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
	publisher := module.Publisher()
	require.NoError(t, module.Close())
	authority := tlscert.NewCA(t)
	settings := gateway.DefaultConfig()
	settings.Auth = newX509AuthConfig(t, authority)
	address := startX509Gateway(t, authority, settings, gateway.WithService(unavailableService{l3b.NewServiceV2(publisher)}))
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
		request *pb.ListVirtualServicesRequestT
	}{
		{"valid", &pb.ListVirtualServicesRequestT{}},
		{"server_limit", &pb.ListVirtualServicesRequestT{Limit: 1001}},
		{"missing_incarnation", &pb.ListVirtualServicesRequestT{Parent: &pb.ObjectRefT{Name: "parent"}}},
		{"oversized_cursor", &pb.ListVirtualServicesRequestT{Cursor: make([]byte, 1025)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, directErr := publisher.ListVirtualServices(ctx, tc.request)
			remote, gatewayErr := pb.Call(ctx, client.ListVirtualServices, tc.request)
			t.Logf("direct=%s gateway=%s", status.Code(directErr), status.Code(gatewayErr))
			require.Nil(t, local)
			require.Nil(t, remote)
			require.Equal(t, codes.Unavailable, status.Code(directErr))
			require.Equal(t, codes.Unavailable, status.Code(gatewayErr), "%v", gatewayErr)
		})
	}
}

type unavailableService struct{ *l3b.ServiceV2 }

// Endpoint is unused because the gateway hosts the service in process.
func (unavailableService) Endpoint() string { return "" }
