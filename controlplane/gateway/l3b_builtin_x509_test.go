package gateway_test

import (
	"context"
	"crypto/tls"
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
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

type l3bIdentityRecorder struct {
	l3b.BackendV2
	identities chan l3b.ResolvedIdentity
}

func (m *l3bIdentityRecorder) OpenHealthStream(ctx context.Context, identity l3b.ResolvedIdentity, _ *pb.OpenHealthStreamRequest) (*pb.OpenHealthStreamResponse, error) {
	select {
	case m.identities <- identity:
		return &pb.OpenHealthStreamResponse{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Test_Gateway_L3BBuiltinX509 checks identity delivery on the health RPC itself.
func Test_Gateway_L3BBuiltinX509(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      auth.Mode
		account   string
		useBundle bool
		want      codes.Code
	}{
		{"resolved", auth.ModeEnabled, "route-operator", false, codes.OK},
		{"unknown_account", auth.ModeEnabled, "stranger", false, codes.Unauthenticated},
		{"no_certificate", auth.ModeEnabled, "", false, codes.PermissionDenied},
		{"audit", auth.ModeAudit, "route-operator", false, codes.Unauthenticated},
		{"bundle_enabled", auth.ModeEnabled, "route-operator", true, codes.Unavailable},
		{"bundle_audit", auth.ModeAudit, "route-operator", true, codes.Unauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := l3b.DefaultConfig()
			config.MemoryPath = xcfg.MustNonEmptyString(nativetest.NewAgentStorage(t, true).Path)
			config.MemoryRequirements = xcfg.MustNonZero(datasize.MB)
			config.InstanceID = xcfg.NewRequired(uint32(0))
			recorder := &l3bIdentityRecorder{identities: make(chan l3b.ResolvedIdentity, 1)}
			var module gateway.Service
			if tc.useBundle {
				modules, err := bundle.NewBundle(bundle.ModulesConfig{L3B: xcfg.NewOptional(*config)}, bundle.DevicesConfig{})
				require.NoError(t, err)
				require.Len(t, modules.Services(), 1)
				module = modules.Services()[0]
			} else {
				factory := func(*agent.Agent, ...cpconfig.UpdateOption) l3b.BackendV2 { return recorder }
				attached, err := l3b.NewL3BModule(config, l3b.WithV2Backend(factory, bundle.L3BIdentity))
				require.NoError(t, err)
				module = attached
			}
			require.Equal(t, []string{pb.L3BService_ServiceDesc.ServiceName}, module.ServicesNames())
			authority := tlscert.NewCA(t)
			settings := gateway.DefaultConfig()
			settings.Auth = newX509AuthConfig(t, authority)
			settings.Auth.Mode = tc.mode
			address := startX509Gateway(t, authority, settings, gateway.WithBuiltinService(module))
			transport := &tls.Config{RootCAs: authority.Pool(), MinVersion: tls.VersionTLS12}
			if tc.account != "" {
				transport.Certificates = []tls.Certificate{authority.IssueClient(t, tc.account).Certificate}
			}
			connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(transport)))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, connection.Close()) })
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if tc.account == "route-operator" {
				listing, err := ynpb.NewGatewayClient(connection).ListServices(ctx, &ynpb.ListServicesRequest{})
				require.NoError(t, err)
				var kinds []ynpb.BackendKind
				for _, entry := range listing.GetServices() {
					if entry.GetBackend().GetName() == pb.L3BService_ServiceDesc.ServiceName {
						kinds = append(kinds, entry.GetKind())
					}
				}
				require.Equal(t, []ynpb.BackendKind{ynpb.BackendKind_BACKEND_KIND_BUILTIN}, kinds)
			}
			_, err = pb.NewL3BServiceClient(connection).OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{
				AssignmentId: []byte("assignment"),
				ActivationId: []byte("activation"),
			})
			require.Equal(t, tc.want, status.Code(err), "%v", err)
			if tc.useBundle {
				if tc.mode == auth.ModeEnabled {
					// Distinguish the publisher's temporary refusal from a missing resolver.
					require.ErrorContains(t, err, "health authority unavailable")
				}
				return
			}
			if tc.want == codes.OK {
				require.Len(t, recorder.identities, 1)
				require.Equal(t, l3b.ResolvedIdentity{Username: tc.account, AuthMethod: "x509"}, <-recorder.identities)
			} else {
				require.Empty(t, recorder.identities)
			}
		})
	}
}
