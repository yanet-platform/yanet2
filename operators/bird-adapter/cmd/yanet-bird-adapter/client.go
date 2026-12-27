package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	adapterfb "github.com/yanet-platform/yanet2/operators/bird-adapter/adapterfb/v1"
)

// logLevelFlag wraps zapcore.Level to implement pflag.Value interface.
type logLevelFlag struct {
	zapcore.Level
}

func (f *logLevelFlag) Type() string {
	return "level"
}

var clientCmdArgs struct {
	ServerConfigPath string
	ConfigName       string
	Sockets          []string
	LogLevel         logLevelFlag
	SourceV4         string
	SourceV6         string
}

func init() {
	// Initialize LogLevel with InvalidLevel to distinguish "not set" from "info" (0)
	clientCmdArgs.LogLevel.Level = zapcore.InvalidLevel
}

var clientCmd = &cobra.Command{
	Use:   "client",
	Short: "Reconfigure a running BIRD adapter server",
	Long: `Send a BIRD import configuration to an already-running BIRD adapter server.
Use this for runtime reconfiguration — the server also applies a startup import from its own YAML config.`,
	Run: func(cmd *cobra.Command, args []string) {
		if err := runClient(); err != nil {
			fmt.Printf("ERROR: %v\n", err)
			os.Exit(1)
		}
	},
}

func init() {
	clientCmd.Flags().StringVarP(&clientCmdArgs.ServerConfigPath, "server-config", "s", "", "Path to the server configuration file (required)")
	clientCmd.Flags().StringVar(&clientCmdArgs.ConfigName, "config", "", "Configuration name (required)")
	clientCmd.Flags().StringSliceVar(&clientCmdArgs.Sockets, "sockets", nil, "List of BIRD socket paths (required)")
	clientCmd.Flags().Var(&clientCmdArgs.LogLevel, "log-level", "Log level of this import's own log. If not set, that log is off; the service log is written regardless.")
	clientCmd.Flags().StringVar(&clientCmdArgs.SourceV4, "source-v4", "", "Ignored")
	clientCmd.Flags().StringVar(&clientCmdArgs.SourceV6, "source-v6", "", "Ignored")
	// The route operator publishes the MPLS tables with the sources of its
	// own mpls config, so these flags are only kept for older scripts.
	clientCmd.Flags().MarkDeprecated("source-v4", "the route operator's mpls.source_v4 config sets it")
	clientCmd.Flags().MarkDeprecated("source-v6", "the route operator's mpls.source_v6 config sets it")

	clientCmd.MarkFlagRequired("server-config")
	clientCmd.MarkFlagRequired("config")
	clientCmd.MarkFlagRequired("sockets")
}

func runClient() error {
	if len(clientCmdArgs.Sockets) == 0 {
		return fmt.Errorf("at least one BIRD socket path must be provided")
	}

	// Load server config to get the adapter address
	serverCfg, err := xcfg.LoadConfig[ServerConfig](clientCmdArgs.ServerConfigPath, xcfg.WithEnv())
	if err != nil {
		return fmt.Errorf("failed to load server config: %w", err)
	}

	fmt.Printf("Connecting to BIRD adapter at %s...\n", serverCfg.ListenAddr)

	// Create gRPC connection to the adapter server
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := grpc.NewClient(
		serverCfg.ListenAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.UseCompressor(xgrpc.ZstdName)),
	)
	if err != nil {
		return fmt.Errorf("failed to connect to adapter server: %w", err)
	}
	defer conn.Close()

	client := adapterfb.NewAdapterServiceClient(conn)

	fmt.Printf("Configuring with config '%s'...\n", clientCmdArgs.ConfigName)

	var logLevel string
	if clientCmdArgs.LogLevel.Level != zapcore.InvalidLevel {
		logLevel = clientCmdArgs.LogLevel.String()
	}

	request := adapterfb.NewSetupConfigRequest(clientCmdArgs.ConfigName, &adapterfb.ImportConfigT{
		Sockets:  clientCmdArgs.Sockets,
		LogLevel: logLevel,
	})
	_, err = client.SetupConfig(ctx, request)
	if err != nil {
		return fmt.Errorf("failed to setup config: %w", err)
	}

	fmt.Println("Successfully configured")
	return nil
}

var listSessionsCmdArgs struct {
	ServerConfigPath string
}

var listSessionsCmd = &cobra.Command{
	Use:   "list-sessions",
	Short: "List active BIRD import sessions",
	Long:  `List all active BIRD import sessions on the adapter server.`,
	Run: func(cmd *cobra.Command, args []string) {
		if err := runListSessions(); err != nil {
			fmt.Printf("ERROR: %v\n", err)
			os.Exit(1)
		}
	},
}

func init() {
	listSessionsCmd.Flags().StringVarP(&listSessionsCmdArgs.ServerConfigPath, "server-config", "s", "", "Path to the server configuration file (required)")
	listSessionsCmd.MarkFlagRequired("server-config")
}

func runListSessions() error {
	// Load server config to get the adapter address
	serverCfg, err := xcfg.LoadConfig[ServerConfig](listSessionsCmdArgs.ServerConfigPath, xcfg.WithEnv())
	if err != nil {
		return fmt.Errorf("failed to load server config: %w", err)
	}

	// Create gRPC connection to the adapter server
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := grpc.NewClient(
		serverCfg.ListenAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.UseCompressor(xgrpc.ZstdName)),
	)
	if err != nil {
		return fmt.Errorf("failed to connect to adapter server: %w", err)
	}
	defer conn.Close()

	client := adapterfb.NewAdapterServiceClient(conn)

	response, err := client.ListSessions(ctx, adapterfb.NewListSessionsRequest())
	if err != nil {
		return fmt.Errorf("failed to list sessions: %w", err)
	}

	count := response.SessionsLength()
	if count == 0 {
		fmt.Println("No active sessions")
		return nil
	}

	fmt.Printf("Active sessions (%d):\n", count)
	fmt.Println(strings.Repeat("-", 80))

	for idx := range count {
		var session adapterfb.SessionInfo
		response.Sessions(&session, idx)
		createdAt := time.Unix(0, session.CreatedAt())
		uptime := time.Since(createdAt).Round(time.Second)

		connStateStr := connectionStateToString(session.ConnectionState())

		fmt.Printf("Name:       %s\n", session.Name())
		fmt.Printf("Sockets:    %s\n", socketPaths(&session))
		fmt.Printf("Created:    %s (uptime: %s)\n", createdAt.Format(time.RFC3339), uptime)
		fmt.Printf("Connection: %s\n", connStateStr)
		if holding := session.Replacing(nil); holding != nil {
			holdingCreatedAt := time.Unix(0, holding.CreatedAt())
			fmt.Println("Status:     pending, takes over once the holder below stops")
			fmt.Printf("Holding:    sockets %s, created %s (uptime: %s), connection %s\n",
				socketPaths(holding),
				holdingCreatedAt.Format(time.RFC3339),
				time.Since(holdingCreatedAt).Round(time.Second),
				connectionStateToString(holding.ConnectionState()),
			)
		}
		fmt.Println(strings.Repeat("-", 80))
	}

	return nil
}

func socketPaths(session *adapterfb.SessionInfo) string {
	var paths strings.Builder
	for idx := range session.SocketsLength() {
		if idx != 0 {
			paths.WriteString(", ")
		}
		paths.Write(session.Sockets(idx))
	}
	return paths.String()
}

func connectionStateToString(state adapterfb.ConnectionState) string {
	if name, ok := adapterfb.EnumNamesConnectionState[state]; ok {
		return name
	}
	return "UNKNOWN"
}
