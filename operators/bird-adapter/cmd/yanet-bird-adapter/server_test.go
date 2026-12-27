package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/testutils/memnet"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	birdadapter "github.com/yanet-platform/yanet2/operators/bird-adapter"
	adapterfb "github.com/yanet-platform/yanet2/operators/bird-adapter/adapterfb/v1"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

// Test_ShippedDefaultConfig_MatchesServerConfig guards against drift between
// the shipped default config file and the ServerConfig struct.
//
// The shipped example is checked strictly so renamed keys cannot silently
// stop configuring their fields. Runtime loading tolerates additional keys.
func Test_ShippedDefaultConfig_MatchesServerConfig(t *testing.T) {
	cfg, err := xcfg.LoadConfig[ServerConfig]("../../etc/yanet2/bird-adapter-default.yaml", xcfg.WithKnownFields())
	require.NoError(t, err)

	expected := DefaultServerConfig()
	expectedBIRD := BIRDConfig{}
	expectedBIRD.Default()
	expected.BIRD = xcfg.NewOptional(expectedBIRD)
	require.Equal(t, expected, cfg)
}

// Test_LoadConfig_BIRDBlockSemantics covers absent and present startup BIRD
// configuration, including nested defaults and explicit disabling.
func Test_LoadConfig_BIRDBlockSemantics(t *testing.T) {
	defaultBIRD := BIRDConfig{}
	defaultBIRD.Default()
	partialBIRD := defaultBIRD
	partialBIRD.Name = "route1"
	emptyNameBIRD := defaultBIRD
	emptyNameBIRD.Name = ""

	tests := []struct {
		name     string
		config   []byte
		wantBIRD *BIRDConfig
	}{
		{
			name: "old-style config without bird block",
			config: []byte(`logging:
  level: info
listen_addr: "localhost:50051"
route_operator_endpoint: "[::1]:8080"
`),
		},
		{
			name:     "present block gets nested defaults",
			config:   []byte("bird:\n  name: route1\n"),
			wantBIRD: &partialBIRD,
		},
		{
			name:     "empty name disables import",
			config:   []byte("bird:\n  name: \"\"\n"),
			wantBIRD: &emptyNameBIRD,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "server.yaml")
			require.NoError(t, os.WriteFile(configPath, tc.config, 0o600))

			cfg, err := xcfg.LoadConfig[ServerConfig](configPath, xcfg.WithKnownFields())
			require.NoError(t, err)
			if tc.wantBIRD == nil {
				require.Nil(t, cfg.BIRD.Unwrap())
				return
			}

			require.Equal(t, tc.wantBIRD, cfg.BIRD.Unwrap())
		})
	}
}

// Test_BIRDConfig_Validate asserts that an empty name disables the startup
// import regardless of the other fields, and that a filled-in name requires
// a socket.
func Test_BIRDConfig_Validate(t *testing.T) {
	validSockets := []string{"/var/run/bird/yanet-master4.sock"}

	tests := []struct {
		name    string
		cfg     BIRDConfig
		wantErr bool
	}{
		{
			name:    "disabled",
			cfg:     BIRDConfig{},
			wantErr: false,
		},
		{
			name: "empty name disables import despite sockets set",
			cfg: BIRDConfig{
				Sockets: validSockets,
			},
			wantErr: false,
		},
		{
			name: "missing sockets",
			cfg: BIRDConfig{
				Name: "route0",
			},
			wantErr: true,
		},
		{
			name: "fully valid",
			cfg: BIRDConfig{
				Name:    "route0",
				Sockets: validSockets,
			},
			wantErr: false,
		},
		{
			name: "negative dump threshold",
			cfg: BIRDConfig{
				Name:          "route0",
				Sockets:       validSockets,
				DumpThreshold: -1,
			},
			wantErr: true,
		},
		{
			name: "negative dump timeout",
			cfg: BIRDConfig{
				Name:        "route0",
				Sockets:     validSockets,
				DumpTimeout: -time.Second,
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// idleRouteOperator keeps each import's stream open until replacement.
type idleRouteOperator struct {
	operatorfb.UnimplementedRouteServiceServer
}

func (m *idleRouteOperator) FeedRIB(stream grpc.ClientStreamingServer[operatorfb.FeedRIBRequest, xgrpc.FlatBuffer[operatorfb.UpdateSummary]]) error {
	<-stream.Context().Done()
	return stream.Context().Err()
}

// Test_NewGRPCServer_ReplaceStartupImport verifies that only a valid setup
// can replace the import listed after startup.
func Test_NewGRPCServer_ReplaceStartupImport(t *testing.T) {
	network := memnet.NewNetwork()
	listener := network.Listen("adapter")
	const endpoint = "passthrough:///adapter"
	service := birdadapter.NewAdapterService(endpoint,
		birdadapter.WithRouteOperatorDialOptions(grpc.WithContextDialer(network.Dial)),
		birdadapter.WithBIRDDialer(func(ctx context.Context, path string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}),
	)
	server := newGRPCServer(service)
	operatorfb.RegisterRouteServiceServer(server, &idleRouteOperator{})
	var group errgroup.Group
	group.Go(func() error { return server.Serve(listener) })
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, group.Wait())
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		require.NoError(t, service.Close(ctx))
	})

	connection, err := grpc.NewClient(endpoint,
		grpc.WithContextDialer(network.Dial),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := adapterfb.NewAdapterServiceClient(connection)
	listSession := func() *adapterfb.SessionInfoT {
		t.Helper()
		response, err := client.ListSessions(ctx, adapterfb.NewListSessionsRequest())
		require.NoError(t, err)
		sessions := response.UnPack().Sessions
		require.Len(t, sessions, 1)
		return sessions[0]
	}

	startup := BIRDConfig{Name: "route0", Sockets: []string{"startup.sock"}}
	runStartupImport(ctx, zap.NewNop(), service, startup, "info")
	initial := listSession()
	require.Equal(t, startup.Name, initial.Name)
	require.Equal(t, startup.Sockets, initial.Sockets)
	require.Equal(t, adapterfb.ConnectionStateREADY, initial.ConnectionState)
	require.NotZero(t, initial.CreatedAt)

	replacement := &adapterfb.ImportConfigT{Sockets: []string{"first.sock", "second.sock"}}
	request := adapterfb.NewSetupConfigRequest(startup.Name, replacement)
	err = connection.Invoke(ctx, adapterfb.AdapterService_SetupConfig_FullMethodName, request, new(adapterfb.SetupConfigResponse),
		grpc.ForceCodecV2(encoding.GetCodecV2(xgrpc.FlatBuffersName)), grpc.CallContentSubtype("unsupported"),
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = client.SetupConfig(ctx, adapterfb.NewSetupConfigRequest(startup.Name, &adapterfb.ImportConfigT{}))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Equal(t, initial, listSession())

	_, err = client.SetupConfig(ctx, request)
	require.NoError(t, err)
	current := listSession()
	require.Equal(t, startup.Name, current.Name)
	require.Equal(t, replacement.Sockets, current.Sockets)
	require.Equal(t, adapterfb.ConnectionStateREADY, current.ConnectionState)
	require.Nil(t, current.Replacing)
}
