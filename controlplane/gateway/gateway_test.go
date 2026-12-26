package gateway_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/readiness"
	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/testdata/messages"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/metricsfb/metricstest"
	metricsfb "github.com/yanet-platform/yanet2/common/metricsfb/v1"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth/sshcert"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// kindProbeService is a test Service with no endpoint and no gRPC services
// of its own, registered only to observe the kind each option assigns it.
type kindProbeService struct {
	name     string
	svcNames []string
}

func (m *kindProbeService) Name() string                   { return m.name }
func (m *kindProbeService) Endpoint() string               { return "" }
func (m *kindProbeService) ServicesNames() []string        { return m.svcNames }
func (m *kindProbeService) RegisterService(_ *grpc.Server) {}

// TestNewGateway_DeclaredKindsWired verifies that WithBuiltinService records
// BackendKindBuiltin and WithService records BackendKindInProcess.
//
// The kind follows the registration option alone: both probes report an
// empty endpoint, and the framework one shares the gateway's server while
// the module one gets an in-memory server of its own.
func TestNewGateway_DeclaredKindsWired(t *testing.T) {
	t.Parallel()

	builtinSvc := &kindProbeService{
		name:     "builtin-framework",
		svcNames: []string{"test.BuiltinService"},
	}
	inprocSvc := &kindProbeService{
		name:     "inproc-module",
		svcNames: []string{"test.InProcessService"},
	}

	cfg := gateway.DefaultConfig()
	listener := NewTestListener(t)
	gw, err := gateway.NewGateway(cfg, gateway.WithListener(listener),
		gateway.WithBuiltinService(builtinSvc),
		gateway.WithService(inprocSvc),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	// The module probe is registered by its runner after Run starts, so the
	// listing is polled until both probes are present, not merely until the
	// gateway answers.
	client := ynfb.NewGatewayClient(conn)
	kinds := map[string]ynfb.BackendKind{}
	require.Eventually(t, func() bool {
		response, listErr := client.ListServices(t.Context(), ynfb.NewListServicesRequest())
		if listErr != nil {
			return false
		}

		kinds = map[string]ynfb.BackendKind{}
		for _, entry := range response.UnPack().Services {
			kinds[entry.Backend.Name] = entry.Kind
		}

		_, builtinSeen := kinds["test.BuiltinService"]
		_, inprocSeen := kinds["test.InProcessService"]
		return builtinSeen && inprocSeen
	}, 5*time.Second, 50*time.Millisecond, "gateway did not register both probes")

	// Framework services registered with WithBuiltinService must be built-in.
	require.Equal(t, ynfb.BackendKindBACKEND_KIND_BUILTIN, kinds[ynfb.Gateway_ServiceDesc.ServiceName], "Gateway must be built-in")
	require.Equal(t, ynfb.BackendKindBACKEND_KIND_BUILTIN, kinds[ynfb.AuthService_ServiceDesc.ServiceName], "AuthService must be built-in")
	require.NotContains(t, kinds, "controlplane.ynpb.v1.Auth", "stale Auth identity must be absent")
	require.NotContains(t, kinds, "controlplane.ynpb.v1.AuthService")
	require.Equal(t, ynfb.BackendKindBACKEND_KIND_BUILTIN, kinds["test.BuiltinService"], "WithBuiltinService must yield built-in kind")

	// Module/device services registered with WithService must be in-process.
	require.Equal(t, ynfb.BackendKindBACKEND_KIND_IN_PROCESS, kinds["test.InProcessService"], "WithService must yield in-process kind")

	cancel()
	require.NoError(t, group.Wait())
}

// newFreeAddress returns a loopback address that was free when checked, for
// a server that has to bind a listener of its own.
func newFreeAddress(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	return address
}

// newTestServerTLS issues a throwaway server certificate for 127.0.0.1 from
// a private CA and returns its PEM files with a pool trusting that CA.
func newTestServerTLS(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()

	ca := tlscert.NewCA(t)
	server := ca.IssueServer(t, "127.0.0.1")

	return server.CertFile, server.KeyFile, ca.Pool()
}

// Test_Gateway_HTTPProxy_ReachesBuiltinOverTLS verifies that with server TLS
// configured the HTTP surface still reaches gateway-hosted services.
func Test_Gateway_HTTPProxy_ReachesBuiltinOverTLS(t *testing.T) {
	t.Parallel()

	certFile, keyFile, pool := newTestServerTLS(t)

	httpListener := NewTestListener(t)
	cfg := gateway.DefaultConfig()
	cfg.Server.HTTPEndpoint = httpListener.Addr().String()
	cfg.Server.TLS = &gateway.TLSConfig{
		KeyPairs: []xgrpc.KeyPairConfig{tlscert.FileKeyPair(t, certFile, keyFile)},
	}

	listener := NewTestListener(t)
	gw, err := gateway.NewGateway(cfg,
		gateway.WithLog(zap.NewNop()),
		gateway.WithListener(listener),
		gateway.WithHTTPListener(httpListener),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
		Timeout: 5 * time.Second,
	}
	requireHTTPListServices(t, client, "https://"+cfg.Server.HTTPEndpoint)
}

// newClientTLSCredentials returns client transport credentials trusting
// only the certificates in pool.
func newClientTLSCredentials(pool *x509.CertPool) credentials.TransportCredentials {
	return credentials.NewTLS(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
}

// runGateway runs a gateway built from cfg and the given options until the
// test ends, failing the test if the run ends with an error.
//
// A silent log applies before the given options, so they may replace it.
func runGateway(t *testing.T, cfg gateway.Config, options ...gateway.GatewayOption) {
	t.Helper()

	defaults := []gateway.GatewayOption{gateway.WithLog(zap.NewNop())}
	gw, err := gateway.NewGateway(cfg, append(defaults, options...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})
}

// newTLSListenerConfig returns a TLS listener config at endpoint serving the
// given PEM pair.
func newTLSListenerConfig(t *testing.T, endpoint, certFile, keyFile string) *gateway.TLSListenerConfig {
	t.Helper()

	return &gateway.TLSListenerConfig{
		Endpoint: xcfg.MustNonEmptyString(endpoint),
		KeyPairs: []xgrpc.KeyPairConfig{tlscert.FileKeyPair(t, certFile, keyFile)},
	}
}

// startDedicatedTLSGateway runs a gateway whose gRPC section serves
// plaintext on one listener and TLS with the given PEM pair on another until
// the test ends, returning the plaintext listener and then the TLS one.
//
// Both listeners are pre-bound and injected in place of the section's
// endpoints. The given options apply after the listeners and a silent log.
func startDedicatedTLSGateway(
	t *testing.T,
	cfg gateway.Config,
	certFile, keyFile string,
	options ...gateway.GatewayOption,
) (net.Listener, net.Listener) {
	t.Helper()

	plaintext := NewTestListener(t)
	secure := NewTestListener(t)
	cfg.Server.GRPC = &gateway.ListenerConfig{
		Endpoint: plaintext.Addr().String(),
		TLS:      newTLSListenerConfig(t, secure.Addr().String(), certFile, keyFile),
	}

	listeners := []gateway.GatewayOption{
		gateway.WithListener(plaintext),
		gateway.WithTLSListener(secure),
	}
	runGateway(t, cfg, append(listeners, options...)...)

	return plaintext, secure
}

// dialGateway opens a client connection to address with the given transport
// credentials, closed when the test ends.
func dialGateway(t *testing.T, address string, transportCredentials credentials.TransportCredentials) *grpc.ClientConn {
	t.Helper()

	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(transportCredentials))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// requireListServices fails the test unless conn reaches the gateway's own
// service listing within a bounded wait.
func requireListServices(t *testing.T, conn *grpc.ClientConn) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	_, err := ynfb.NewGatewayClient(conn).ListServices(ctx, ynfb.NewListServicesRequest(), grpc.WaitForReady(true))
	require.NoError(t, err)
}

// introspectionBody builds an HTTP request for the caller's own identity.
func introspectionBody() []byte {
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&ynfb.IntrospectTokenRequestT{}).Pack(builder))
	return builder.FinishedBytes()
}

// listServicesBody builds the binary request for the HTTP registry endpoint.
func listServicesBody() []byte {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.ListServicesRequestT{}).Pack(builder))
	return builder.FinishedBytes()
}

// requireHTTPListServices verifies that the HTTP registry reports itself.
func requireHTTPListServices(t *testing.T, client *http.Client, baseURL string) {
	t.Helper()

	response, body := postUntilAnswered(t, client, baseURL+"/api"+ynfb.Gateway_ListServices_FullMethodName,
		"application/flatbuffers", listServicesBody(),
	)
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	require.Equal(t, "application/flatbuffers", response.Header.Get("Content-Type"))
	var listing ynfb.ListServicesResponse
	require.True(t, listing.InitFlatBuffer(body))
	require.True(t, hasService(listing.UnPack().Services, ynfb.Gateway_ServiceDesc.ServiceName))
}

// Test_Gateway_DedicatedTLS_ServesEveryBackendKindOnBothListeners verifies
// that with a gRPC section serving plaintext and TLS side by side, a
// plaintext and a TLS client alike reach a built-in, an in-process and an
// external service.
func Test_Gateway_DedicatedTLS_ServesEveryBackendKindOnBothListeners(t *testing.T) {
	t.Parallel()

	certFile, keyFile, pool := newTestServerTLS(t)
	plaintextListener, tlsListener := startDedicatedTLSGateway(
		t, gateway.DefaultConfig(), certFile, keyFile, gateway.WithService(&healthService{}),
	)

	backendListener := NewTestListener(t)
	backend := grpc.NewServer()
	backend.RegisterService(&cancelProbeServiceDesc, &auditProbeServer{})
	go func() { _ = backend.Serve(backendListener) }()
	t.Cleanup(backend.Stop)

	plaintext := dialGateway(t, plaintextListener.Addr().String(), insecure.NewCredentials())
	secure := dialGateway(t, tlsListener.Addr().String(), newClientTLSCredentials(pool))

	request := ynfb.NewRegisterRequest(cancelProbeServiceName, backendListener.Addr().String())
	registerCtx, cancelRegister := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelRegister()
	_, err := ynfb.NewGatewayClient(plaintext).Register(registerCtx, request, grpc.WaitForReady(true))
	require.NoError(t, err)

	clients := []struct {
		name string
		conn *grpc.ClientConn
	}{
		{name: "plaintext", conn: plaintext},
		{name: "TLS", conn: secure},
	}
	cases := []struct {
		name  string
		reach func(t *testing.T, conn *grpc.ClientConn)
	}{
		{
			name:  "built-in",
			reach: requireListServices,
		},
		{
			name: "in-process",
			reach: func(t *testing.T, conn *grpc.ClientConn) {
				// The runner registers the module after Run starts, so the
				// check is retried while the service is still unknown, each
				// attempt under a deadline of its own.
				var response *grpc_health_v1.HealthCheckResponse
				require.Eventually(t, func() bool {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()

					var checkErr error
					response, checkErr = grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
					return checkErr == nil
				}, 5*time.Second, 50*time.Millisecond, "in-process service did not answer")
				require.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, response.GetStatus())
			},
		},
		{
			name: "external",
			reach: func(t *testing.T, conn *grpc.ClientConn) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()

				err := conn.Invoke(ctx, cancelProbeFullMethod, &emptypb.Empty{}, &emptypb.Empty{})
				require.Equal(t, codes.FailedPrecondition, status.Code(err), "backend rejection must come back: %v", err)
			},
		},
	}

	for _, client := range clients {
		for _, tc := range cases {
			t.Run(client.name+" client reaches "+tc.name+" service", func(t *testing.T) {
				tc.reach(t, client.conn)
			})
		}
	}
}

// Test_Gateway_DedicatedTLS_TLSListenerRefusesPlaintextClient verifies that
// a plaintext client is not served on the dedicated TLS listener, so the TLS
// port never serves plaintext.
func Test_Gateway_DedicatedTLS_TLSListenerRefusesPlaintextClient(t *testing.T) {
	t.Parallel()

	certFile, keyFile, pool := newTestServerTLS(t)
	plaintextListener, tlsListener := startDedicatedTLSGateway(t, gateway.DefaultConfig(), certFile, keyFile)
	tlsAddress := tlsListener.Addr().String()

	// Both listeners already serve their own protocol, so the refusal below
	// comes from the mismatch rather than from a gateway still starting.
	requireListServices(t, dialGateway(t, plaintextListener.Addr().String(), insecure.NewCredentials()))
	requireListServices(t, dialGateway(t, tlsAddress, newClientTLSCredentials(pool)))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	client := ynfb.NewGatewayClient(dialGateway(t, tlsAddress, insecure.NewCredentials()))
	_, err := client.ListServices(ctx, ynfb.NewListServicesRequest())
	require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
}

// connectionAgeHealthService holds one unary call and a stream until released.
//
// Response headers identify the TCP connection serving each unary call.
type connectionAgeHealthService struct {
	grpc_health_v1.UnimplementedHealthServer
	Started chan string
	Release chan struct{}
}

func (m *connectionAgeHealthService) Name() string     { return "connection-age-health" }
func (m *connectionAgeHealthService) Endpoint() string { return "" }

func (m *connectionAgeHealthService) ServicesNames() []string {
	return []string{grpc_health_v1.Health_ServiceDesc.ServiceName}
}

func (m *connectionAgeHealthService) RegisterService(server *grpc.Server) {
	grpc_health_v1.RegisterHealthServer(server, m)
}

func (m *connectionAgeHealthService) Check(
	ctx context.Context,
	request *grpc_health_v1.HealthCheckRequest,
) (*grpc_health_v1.HealthCheckResponse, error) {
	remote, ok := peer.FromContext(ctx)
	if !ok || remote.Addr == nil {
		return nil, status.Error(codes.Internal, "missing transport peer")
	}
	// Committing headers prevents a held call from being transparently replayed.
	if err := grpc.SendHeader(ctx, metadata.Pairs("test-peer", remote.Addr.String())); err != nil {
		return nil, err
	}
	if request.GetService() == "hold" {
		select {
		case m.Started <- remote.Addr.String():
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case <-m.Release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}

func (m *connectionAgeHealthService) Watch(
	request *grpc_health_v1.HealthCheckRequest,
	stream grpc.ServerStreamingServer[grpc_health_v1.HealthCheckResponse],
) error {
	if err := stream.Send(&grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}); err != nil {
		return err
	}
	select {
	case <-m.Release:
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
	return stream.Send(&grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_NOT_SERVING})
}

// Test_Gateway_TLSConnectionAge_ReconnectsWithoutRPCFailures verifies that
// repeated TLS retirement preserves active calls and keeps new RPCs successful.
//
// One client keeps issuing unary calls while a held call and a stream remain
// open across reconnects.
func Test_Gateway_TLSConnectionAge_ReconnectsWithoutRPCFailures(t *testing.T) {
	t.Parallel()

	ca := tlscert.NewCA(t)
	server := ca.IssueServer(t, "127.0.0.1")
	certificate := ca.IssueClient(t, "route-operator")
	listener := NewTestListener(t)
	config := gateway.DefaultConfig()
	config.Auth = newX509AuthConfig(t, ca)
	config.Server.GRPC = &gateway.ListenerConfig{
		TLS: newTLSListenerConfig(t, listener.Addr().String(), server.CertFile, server.KeyFile),
	}
	config.Server.GRPC.TLS.MaxConnectionAge = time.Second
	service := &connectionAgeHealthService{
		Started: make(chan string, 1),
		Release: make(chan struct{}),
	}
	runGateway(t, config,
		gateway.WithTLSListener(listener),
		gateway.WithBuiltinService(service),
	)
	connection, err := operator.DialGateway(
		operator.GatewayConfig{
			Name:     "connection-age",
			Endpoint: xcfg.MustNonEmptyString(listener.Addr().String()),
			TLS: &xgrpc.ClientTLSConfig{
				CAFile: ca.BundleFile(),
				KeyPairs: []xgrpc.KeyPairConfig{
					tlscert.FileKeyPair(t, certificate.CertFile, certificate.KeyFile),
				},
			},
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := grpc_health_v1.NewHealthClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	var wg errgroup.Group
	heldDone := make(chan struct{})
	defer func() {
		cancel()
		_ = wg.Wait()
	}()
	wg.Go(func() error {
		defer close(heldDone)
		response, err := client.Check(ctx, &grpc_health_v1.HealthCheckRequest{Service: "hold"})
		if err != nil {
			return err
		}
		if response.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
			return fmt.Errorf("held call returned %s", response.GetStatus())
		}
		return nil
	})
	peers := map[string]struct{}{}
	select {
	case address := <-service.Started:
		peers[address] = struct{}{}
	case <-heldDone:
		require.NoError(t, wg.Wait(), "held call failed before reaching the gateway")
		t.Fatal("held call completed before release")
	case <-ctx.Done():
		t.Fatal("held call did not reach the gateway:", ctx.Err())
	}
	stream, err := client.Watch(ctx, &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)
	response, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, response.GetStatus())

	// Successful calls from four peers prove three usable replacement transports.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for len(peers) < 4 {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("expected three reconnects, saw %d peers: %v", len(peers), ctx.Err())
		}
		callContext, cancelCall := context.WithTimeout(ctx, 2*time.Second)
		var headers metadata.MD
		response, err := client.Check(callContext, &grpc_health_v1.HealthCheckRequest{}, grpc.Header(&headers))
		cancelCall()
		require.NoError(t, err, "unary call failed during TLS retirement")
		require.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, response.GetStatus())
		addresses := headers.Get("test-peer")
		require.Len(t, addresses, 1)
		peers[addresses[0]] = struct{}{}
	}

	close(service.Release)
	require.NoError(t, wg.Wait(), "held unary call failed across TLS retirement")
	response, err = stream.Recv()
	require.NoError(t, err, "stream failed across TLS retirement")
	require.Equal(t, grpc_health_v1.HealthCheckResponse_NOT_SERVING, response.GetStatus())
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)
}

// Test_Gateway_SectionsFromYAML_ReplaceDeprecatedEndpoint verifies that Run
// binds the gRPC and HTTP sections decoded from YAML, plaintext and TLS
// alike, and ignores the deprecated endpoint beside them, which points at an
// occupied address.
func Test_Gateway_SectionsFromYAML_ReplaceDeprecatedEndpoint(t *testing.T) {
	t.Parallel()

	certFile, keyFile, pool := newTestServerTLS(t)
	occupied := NewTestListener(t)
	plaintextAddress := newFreeAddress(t)
	tlsAddress := newFreeAddress(t)
	httpAddress := newFreeAddress(t)

	text := "endpoint: " + strconv.Quote(occupied.Addr().String()) + "\n" +
		"grpc:\n" +
		"  endpoint: " + strconv.Quote(plaintextAddress) + "\n" +
		"  tls:\n" +
		"    endpoint: " + strconv.Quote(tlsAddress) + "\n" +
		"    key_pairs:\n" +
		"      - type: file\n" +
		"        config:\n" +
		"          cert_file: " + strconv.Quote(certFile) + "\n" +
		"          key_file: " + strconv.Quote(keyFile) + "\n" +
		"http:\n" +
		"  endpoint: " + strconv.Quote(httpAddress) + "\n"
	cfg := gateway.DefaultConfig()
	require.NoError(t, xcfg.Decode([]byte(text), &cfg.Server, xcfg.WithKnownFields()))

	runGateway(t, cfg)

	requireListServices(t, dialGateway(t, plaintextAddress, insecure.NewCredentials()))
	requireListServices(t, dialGateway(t, tlsAddress, newClientTLSCredentials(pool)))
	requireHTTPListServices(t, &http.Client{Timeout: 5 * time.Second}, "http://"+httpAddress)
}

// Test_Gateway_TLSOnly_HTTPSReachesBuiltin verifies that with gRPC served
// over TLS alone, the HTTPS listener of the HTTP section still reaches a
// built-in service through the in-memory loopback.
func Test_Gateway_TLSOnly_HTTPSReachesBuiltin(t *testing.T) {
	t.Parallel()

	certFile, keyFile, pool := newTestServerTLS(t)
	secure := NewTestListener(t)
	httpsListener := NewTestListener(t)
	httpsAddress := httpsListener.Addr().String()

	cfg := gateway.DefaultConfig()
	cfg.Server.GRPC = &gateway.ListenerConfig{
		TLS: newTLSListenerConfig(t, secure.Addr().String(), certFile, keyFile),
	}
	cfg.Server.HTTP = &gateway.ListenerConfig{
		TLS: newTLSListenerConfig(t, httpsAddress, certFile, keyFile),
	}
	runGateway(t, cfg, gateway.WithTLSListener(secure), gateway.WithHTTPSListener(httpsListener))

	requireListServices(t, dialGateway(t, secure.Addr().String(), newClientTLSCredentials(pool)))

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
		Timeout: 5 * time.Second,
	}
	requireHTTPListServices(t, client, "https://"+httpsAddress)
}

// countingHealthService is a Service whose health checker counts the checks
// that reach it.
type countingHealthService struct {
	grpc_health_v1.UnimplementedHealthServer
	checks atomic.Int32
}

func (m *countingHealthService) Name() string     { return "counting-health" }
func (m *countingHealthService) Endpoint() string { return "" }

func (m *countingHealthService) ServicesNames() []string {
	return []string{grpc_health_v1.Health_ServiceDesc.ServiceName}
}

func (m *countingHealthService) RegisterService(server *grpc.Server) {
	grpc_health_v1.RegisterHealthServer(server, m)
}

func (m *countingHealthService) Check(
	ctx context.Context,
	request *grpc_health_v1.HealthCheckRequest,
) (*grpc_health_v1.HealthCheckResponse, error) {
	m.checks.Add(1)
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}

// Test_Gateway_HTTP_RejectsCrossOriginFromUntrustedOrigin verifies that a
// cross-site browser POST that needs no preflight never reaches a backend,
// while a same-origin page and a trusted origin are served.
func Test_Gateway_HTTP_RejectsCrossOriginFromUntrustedOrigin(t *testing.T) {
	t.Parallel()

	const trustedOrigin = "https://ui.example"
	grpcListener, httpListener := NewTestListener(t), NewTestListener(t)
	httpAddress := httpListener.Addr().String()
	health := &countingHealthService{}

	cfg := gateway.DefaultConfig()
	cfg.Server.GRPC = &gateway.ListenerConfig{Endpoint: grpcListener.Addr().String()}
	cfg.Server.HTTP = &gateway.ListenerConfig{
		Endpoint:       httpAddress,
		TrustedOrigins: []string{trustedOrigin},
	}
	runGateway(t, cfg,
		gateway.WithBuiltinService(health),
		gateway.WithListener(grpcListener),
		gateway.WithHTTPListener(httpListener),
	)

	url := "http://" + httpAddress + "/api/" + grpc_health_v1.Health_Check_FullMethodName[1:]
	client := &http.Client{Timeout: 5 * time.Second}
	post := func(site, origin string) (*http.Response, error) {
		request, err := http.NewRequest(http.MethodPost, url, strings.NewReader("{}"))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "text/plain")
		request.Header.Set("Sec-Fetch-Site", site)
		request.Header.Set("Origin", origin)
		return client.Do(request)
	}

	cases := []struct {
		name   string
		site   string
		origin string
		status int
		cors   string
	}{
		{name: "cross-site", site: "cross-site", origin: "https://evil.example", status: http.StatusForbidden},
		{name: "same-origin", site: "same-origin", origin: "http://" + httpAddress, status: http.StatusOK},
		{name: "trusted", site: "cross-site", origin: trustedOrigin, status: http.StatusOK, cors: trustedOrigin},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := health.checks.Load()

			var response *http.Response
			require.Eventually(t, func() bool {
				var err error
				response, err = post(tc.site, tc.origin)
				return err == nil
			}, 5*time.Second, 50*time.Millisecond, "HTTP server did not answer")
			defer func() { _ = response.Body.Close() }()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)

			require.Equal(t, tc.status, response.StatusCode, string(body))
			require.Equal(t, tc.cors, response.Header.Get("Access-Control-Allow-Origin"))
			wantChecks := before
			if tc.status == http.StatusOK {
				wantChecks++
			}
			require.Equal(t, wantChecks, health.checks.Load())
		})
	}
}

// lifecycleService is a Service recording that its background job ran and
// that it was closed, under a unique gRPC service name.
type lifecycleService struct {
	name   string
	ran    chan struct{}
	closed chan struct{}
}

// newLifecycleService returns a service whose run and close markers fire
// exactly once, so it expects one gateway run and one close.
func newLifecycleService(name string) *lifecycleService {
	return &lifecycleService{
		name:   name,
		ran:    make(chan struct{}),
		closed: make(chan struct{}),
	}
}

func (m *lifecycleService) Name() string                   { return m.name }
func (m *lifecycleService) Endpoint() string               { return "" }
func (m *lifecycleService) ServicesNames() []string        { return []string{"test." + m.name} }
func (m *lifecycleService) RegisterService(_ *grpc.Server) {}

func (m *lifecycleService) Run(ctx context.Context) error {
	close(m.ran)
	<-ctx.Done()
	return nil
}

func (m *lifecycleService) Close() error {
	close(m.closed)
	return nil
}

// Test_Gateway_HostsRunAndCloseEveryService verifies that the gateway runs
// the background job of a framework service and of a module service alike,
// and closes both on shutdown.
func Test_Gateway_HostsRunAndCloseEveryService(t *testing.T) {
	t.Parallel()

	builtin := newLifecycleService("builtin")
	module := newLifecycleService("module")

	gw, err := gateway.NewGateway(gateway.DefaultConfig(),
		gateway.WithListener(NewTestListener(t)),
		gateway.WithBuiltinService(builtin),
		gateway.WithService(module),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })

	for _, service := range []*lifecycleService{builtin, module} {
		select {
		case <-service.ran:
		case <-time.After(5 * time.Second):
			t.Fatalf("background job of %s did not start", service.name)
		}
	}

	cancel()
	require.NoError(t, group.Wait())
	require.NoError(t, gw.Close())

	for _, service := range []*lifecycleService{builtin, module} {
		select {
		case <-service.closed:
		default:
			t.Fatalf("%s was not closed", service.name)
		}
	}
}

// NewTestListener opens an ephemeral loopback TCP listener for a test to
// pass into WithListener or hold open to occupy a port, registering a
// cleanup that closes it.
//
// It hands back the open listener rather than closing it and returning a
// bare address, which would let another process grab that port first — the
// TOCTOU this helper avoids. Cleanup tolerates an already-closed listener.
func NewTestListener(t *testing.T) net.Listener {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	t.Cleanup(func() { _ = listener.Close() })

	return listener
}

var ynfbReadinessServiceName = ynfb.ReadinessService_ServiceDesc.ServiceName

// blockingReadinessService keeps a stream open until its caller disconnects.
type blockingReadinessService struct{}

func (m *blockingReadinessService) Name() string     { return "blocking-readiness" }
func (m *blockingReadinessService) Endpoint() string { return "" }

func (m *blockingReadinessService) ServicesNames() []string {
	return []string{ynfbReadinessServiceName}
}

func (m *blockingReadinessService) RegisterService(server *grpc.Server) {
	ynfb.RegisterReadinessServiceServer(server, readiness.NewService(readiness.NewTracker(nil)))
}

// watchUntilOpen retries opening a ReadinessService.Watch stream and
// receiving its first message until both succeed, returning the live
// stream.
//
// A fresh gRPC server is not immediately reachable after Run starts, since
// the listener and the client registration both happen asynchronously, so
// the retry absorbs that startup race instead of requiring a fixed sleep.
// The caller's ctx selects the stream's lifetime: pass t.Context() to leave
// the stream open across shutdown, or a derived cancelable context to close
// the watch before the caller waits on shutdown to complete.
func watchUntilOpen(
	t *testing.T,
	ctx context.Context,
	client *ynfb.ReadinessServiceClient,
	options ...grpc.CallOption,
) grpc.ServerStreamingClient[readinessfb.ReadyResponse] {
	t.Helper()

	var stream grpc.ServerStreamingClient[readinessfb.ReadyResponse]
	require.Eventually(t, func() bool {
		var watchErr error
		stream, watchErr = client.Watch(ctx, readinessfb.NewRequest(), options...)
		if watchErr != nil {
			return false
		}

		_, watchErr = stream.Recv()
		return watchErr == nil
	}, 5*time.Second, 50*time.Millisecond, "failed to open readiness watch stream")

	return stream
}

// TestGateway_Run_ShutsDownWithOpenStream verifies that Gateway.Run returns
// within a bounded time after its context is canceled, even while a client
// keeps a server-streaming ReadinessService.Watch call open, reproducing the
// dpkg-upgrade hang a bare GracefulStop causes on the gateway's own server.
func TestGateway_Run_ShutsDownWithOpenStream(t *testing.T) {
	t.Parallel()

	cfg := gateway.DefaultConfig()
	listener := NewTestListener(t)

	gw, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()), gateway.WithListener(listener))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())

	var group errgroup.Group
	group.Go(func() error {
		return gw.Run(ctx)
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	// The stream is deliberately left open: the client never calls
	// CloseSend or cancels its context, matching the reproduction where an
	// open readiness watch wedges GracefulStop forever.
	_ = watchUntilOpen(t, t.Context(), ynfb.NewReadinessServiceClient(conn))

	cancel()

	runErr := make(chan error, 1)
	go func() { runErr <- group.Wait() }()

	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Gateway.Run did not return within the shutdown grace period")
	}
}

// TestGateway_Run_DrainsReadinessOnShutdown verifies that Run drains the
// gateway's readiness tracker after its context is canceled, so an open
// readiness watch observes a shutting-down state before the server stops
// rather than only a dropped connection.
func TestGateway_Run_DrainsReadinessOnShutdown(t *testing.T) {
	t.Parallel()

	cfg := gateway.DefaultConfig()
	listener := NewTestListener(t)

	gw, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()), gateway.WithListener(listener))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())

	var group errgroup.Group
	group.Go(func() error {
		return gw.Run(ctx)
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	readinessClient := ynfb.NewReadinessServiceClient(conn)
	require.Eventually(t, func() bool {
		resp, readyErr := readinessClient.Ready(t.Context(), readinessfb.NewRequest())
		if readyErr != nil {
			return false
		}
		if resp.ScopesLength() != 1 {
			return false
		}
		return resp.UnPack().Scopes[0].State == readinessfb.StateSTATE_READY
	}, 5*time.Second, 50*time.Millisecond, "gateway did not become ready")

	watchCtx, watchCancel := context.WithCancel(t.Context())
	t.Cleanup(watchCancel)

	stream := watchUntilOpen(t, watchCtx, ynfb.NewReadinessServiceClient(conn))

	cancel()

	// A live watch client, not just the tracker's own state, proves the
	// drain reached subscribers while the server was still serving: with
	// the drain moved past the stop, this stream would instead only see
	// the connection drop once GracefulStop's grace period expires.
	drained := make(chan *readinessfb.ReadyResponse, 1)
	go func() {
		resp, recvErr := stream.Recv()
		if recvErr == nil {
			drained <- resp
		}
	}()

	select {
	case resp := <-drained:
		require.Equal(t, 1, resp.ScopesLength())
		scope := resp.UnPack().Scopes[0]
		require.Equal(t, readinessfb.StateSTATE_NOT_READY, scope.State)
		require.Len(t, scope.Reasons, 1)
		require.Equal(t, "SHUTTING_DOWN", scope.Reasons[0].Code)
	case <-time.After(5 * time.Second):
		t.Fatal("readiness watch did not observe a shutting-down state before the server stopped")
	}

	watchCancel()

	runErr := make(chan error, 1)
	go func() { runErr <- group.Wait() }()

	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Gateway.Run did not return within the shutdown grace period")
	}
}

// TestGateway_Run_BindsOwnListenerWhenNoneInjected verifies that Run falls
// back to binding cfg.Server.Endpoint itself when constructed without
// WithListener, by pointing the endpoint at an address a held-open
// NewTestListener keeps occupied for the whole test, so the bind
// deterministically fails rather than racing another process for the port.
func TestGateway_Run_BindsOwnListenerWhenNoneInjected(t *testing.T) {
	t.Parallel()

	occupied := NewTestListener(t)

	cfg := gateway.DefaultConfig()
	cfg.Server.Endpoint = occupied.Addr().String()

	gw, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	require.ErrorContains(t, gw.Run(t.Context()), "failed to initialize gRPC listener")
}

// Test_Gateway_Run_BindsConfiguredHTTPListeners verifies that the gateway
// binds every HTTP endpoint it was configured with and not handed.
//
// Each endpoint points at an address a held-open listener keeps occupied, so
// the bind deterministically fails rather than racing another process for
// the port.
func Test_Gateway_Run_BindsConfiguredHTTPListeners(t *testing.T) {
	t.Parallel()

	certFile, keyFile, _ := newTestServerTLS(t)
	for _, tc := range []struct {
		name string
		http func(endpoint string) *gateway.ListenerConfig
	}{
		{
			name: "plaintext endpoint",
			http: func(endpoint string) *gateway.ListenerConfig {
				return &gateway.ListenerConfig{Endpoint: endpoint}
			},
		},
		{
			name: "tls endpoint",
			http: func(endpoint string) *gateway.ListenerConfig {
				return &gateway.ListenerConfig{TLS: newTLSListenerConfig(t, endpoint, certFile, keyFile)}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			occupied := NewTestListener(t)
			cfg := gateway.DefaultConfig()
			cfg.Server.HTTP = tc.http(occupied.Addr().String())

			gw, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()), gateway.WithListener(NewTestListener(t)))
			require.NoError(t, err)
			t.Cleanup(func() { _ = gw.Close() })

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.ErrorContains(t, gw.Run(ctx), "address already in use")
		})
	}
}

// TestGateway_Director_RegistryMissCarriesReasonTrailer verifies that a
// NotFound for a service the registry has no backend for keeps the exact
// "unknown service" message and also carries the errorReasonMetadataKey
// trailer, so a client can classify the miss without parsing the message.
// The message assertion is deliberate, not incidental: CLIs released
// before the trailer existed classify on that exact text, so changing it
// would break them.
func TestGateway_Director_RegistryMissCarriesReasonTrailer(t *testing.T) {
	t.Parallel()

	cfg := gateway.DefaultConfig()
	listener := NewTestListener(t)

	gw, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()), gateway.WithListener(listener))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())

	var group errgroup.Group
	group.Go(func() error {
		return gw.Run(ctx)
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	var invokeErr error
	var trailer metadata.MD
	require.Eventually(t, func() bool {
		trailer = metadata.MD{}
		invokeErr = conn.Invoke(t.Context(), "/some.unknown.Service/Method", &emptypb.Empty{}, &emptypb.Empty{}, grpc.Trailer(&trailer))
		// A fresh gRPC server is not immediately reachable after Run
		// starts (see watchUntilOpen), so retry past a transient
		// Unavailable from the listener not being up yet instead of
		// requiring a fixed sleep.
		statusErr, ok := status.FromError(invokeErr)
		return ok && statusErr.Code() != codes.Unavailable
	}, 5*time.Second, 50*time.Millisecond, "failed to reach the gateway's director")

	require.Error(t, invokeErr)
	statusErr, ok := status.FromError(invokeErr)
	require.True(t, ok)
	require.Equal(t, codes.NotFound, statusErr.Code())
	require.Equal(t, "unknown service", statusErr.Message())

	require.Equal(t, []string{"service-unregistered"}, trailer.Get("x-yanet-error-reason"))

	cancel()

	runErr := make(chan error, 1)
	go func() { runErr <- group.Wait() }()

	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Gateway.Run did not return within the shutdown grace period")
	}
}

// TestGateway_RunRegistrySweeper_PreserveModeKeepsStaleExternal verifies that
// PreserveStaleBackends keeps a registered external service visible.
func TestGateway_RunRegistrySweeper_PreserveModeKeepsStaleExternal(t *testing.T) {
	t.Parallel()

	cfg := gateway.DefaultConfig()
	cfg.Registry.PreserveStaleBackends = true
	cfg.Registry.TTL = xcfg.MustNonZero(time.Millisecond)
	cfg.Registry.SweepInterval = xcfg.MustNonZero(5 * time.Millisecond)
	listener := NewTestListener(t)

	gw, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()), gateway.WithListener(listener))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})

	backendAddr, entered, results := newCancelProbeServer(t)

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := ynfb.NewGatewayClient(conn)
	require.Eventually(t, func() bool {
		_, err = client.ListServices(t.Context(), ynfb.NewListServicesRequest())
		return err == nil
	}, 5*time.Second, 50*time.Millisecond, "gateway did not become reachable")

	_, err = client.Register(t.Context(), ynfb.NewRegisterRequest(cancelProbeServiceName, backendAddr))
	require.NoError(t, err)

	time.Sleep(50 * time.Millisecond)
	response, err := client.ListServices(t.Context(), ynfb.NewListServicesRequest())
	require.NoError(t, err)
	services := response.UnPack().Services
	require.True(t, hasService(services, cancelProbeServiceName), "preserved entry must remain registered")

	invokeCtx, invokeCancel := context.WithTimeout(t.Context(), 5*time.Second)
	invokeDone := make(chan error, 1)
	go func() {
		invokeDone <- conn.Invoke(invokeCtx, cancelProbeFullMethod, &emptypb.Empty{}, &emptypb.Empty{})
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("preserved backend did not receive the proxied request")
	}

	invokeCancel()
	select {
	case observation := <-results:
		require.ErrorIs(t, observation.err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("preserved backend did not observe request cancellation")
	}
	select {
	case invokeErr := <-invokeDone:
		require.Equal(t, codes.Canceled, status.Code(invokeErr))
	case <-time.After(5 * time.Second):
		t.Fatal("proxied request did not complete after cancellation")
	}

	cancel()
	require.NoError(t, group.Wait())
}

// TestGateway_RunRegistrySweeper_EvictsStaleExternal verifies that the
// gateway removes an external service after its TTL expires.
func TestGateway_RunRegistrySweeper_EvictsStaleExternal(t *testing.T) {
	t.Parallel()

	cfg := gateway.DefaultConfig()
	cfg.Registry.TTL = xcfg.MustNonZero(time.Millisecond)
	cfg.Registry.SweepInterval = xcfg.MustNonZero(5 * time.Millisecond)
	listener := NewTestListener(t)

	gw, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()), gateway.WithListener(listener))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := ynfb.NewGatewayClient(conn)
	require.Eventually(t, func() bool {
		_, err = client.ListServices(t.Context(), ynfb.NewListServicesRequest())
		return err == nil
	}, 5*time.Second, 50*time.Millisecond, "gateway did not become reachable")

	_, err = client.Register(t.Context(), ynfb.NewRegisterRequest("svc.Foo", "127.0.0.1:9000"))
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		response, listErr := client.ListServices(t.Context(), ynfb.NewListServicesRequest())
		return listErr == nil && !hasService(response.UnPack().Services, "svc.Foo")
	}, time.Second, 5*time.Millisecond, "stale external backend must be evicted")

	cancel()
	require.NoError(t, group.Wait())
}

// TestGateway_RunRegistrySweeper_ZeroSweepIntervalFallsBack verifies that a
// zero sweep interval does not panic when Gateway.Run starts the sweeper.
func TestGateway_RunRegistrySweeper_ZeroSweepIntervalFallsBack(t *testing.T) {
	t.Parallel()

	cfg := gateway.DefaultConfig()
	cfg.Registry.SweepInterval = xcfg.NonZero[time.Duration]{}
	listener := NewTestListener(t)

	gw, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()), gateway.WithListener(listener))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })

	require.NoError(t, group.Wait())
}

// TestGateway_RunRegistrySweeper_ZeroTTLFallsBack verifies that a zero TTL
// does not evict a live external service on the first sweep.
func TestGateway_RunRegistrySweeper_ZeroTTLFallsBack(t *testing.T) {
	t.Parallel()

	cfg := gateway.DefaultConfig()
	cfg.Registry.TTL = xcfg.NonZero[time.Duration]{}
	cfg.Registry.SweepInterval = xcfg.MustNonZero(5 * time.Millisecond)
	listener := NewTestListener(t)

	gw, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()), gateway.WithListener(listener))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := ynfb.NewGatewayClient(conn)
	require.Eventually(t, func() bool {
		_, err = client.ListServices(t.Context(), ynfb.NewListServicesRequest())
		return err == nil
	}, 5*time.Second, 50*time.Millisecond, "gateway did not become reachable")

	_, err = client.Register(t.Context(), ynfb.NewRegisterRequest("svc.Foo", "127.0.0.1:9000"))
	require.NoError(t, err)
	time.Sleep(50 * time.Millisecond)

	response, err := client.ListServices(t.Context(), ynfb.NewListServicesRequest())
	require.NoError(t, err)
	require.True(t, hasService(response.UnPack().Services, "svc.Foo"), "live entry must survive the fallback ttl")

	cancel()
	require.NoError(t, group.Wait())
}

// findRegisteredService looks up a service by name in a ListServices
// response, returning the entry and whether it was found.
func findRegisteredService(response *ynfb.ListServicesResponse, name string) (*ynfb.RegisteredBackendT, bool) {
	for _, entry := range response.UnPack().Services {
		if entry.Backend.Name == name {
			return entry, true
		}
	}
	return nil, false
}

// Test_Gateway_RunRegistrySweeper_SparesHeartbeatRegistration verifies that
// a service kept registered by the operator registration heartbeat survives
// many registry sweeps that evict a sibling registered only once.
//
// It reproduces a production outage where an operator that registered once
// vanished from the gateway as soon as the sweeper's TTL elapsed. Both the
// looped service and the one-shot control run against the same gateway, so
// the contrast shares one sweeper and one clock.
func Test_Gateway_RunRegistrySweeper_SparesHeartbeatRegistration(t *testing.T) {
	t.Parallel()

	cfg := gateway.DefaultConfig()
	listener := NewTestListener(t)
	cfg.Registry.TTL = xcfg.MustNonZero(time.Second)
	cfg.Registry.SweepInterval = xcfg.MustNonZero(25 * time.Millisecond)

	gw, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()), gateway.WithListener(listener))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	wg, wgContext := errgroup.WithContext(ctx)
	defer func() {
		cancel()
		require.ErrorIs(t, wg.Wait(), context.Canceled)
	}()

	wg.Go(func() error {
		return gw.Run(wgContext)
	})

	connection, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })

	client := ynfb.NewGatewayClient(connection)

	require.Eventually(t, func() bool {
		_, listErr := client.ListServices(t.Context(), ynfb.NewListServicesRequest())
		return listErr == nil
	}, 5*time.Second, 50*time.Millisecond, "failed to reach the gateway's ListServices RPC")

	loopedServiceName := "test.LoopedService"
	oneShotServiceName := "test.OneShotService"
	// These are registry keys only: registration records the address
	// without ever connecting to it, and nothing in this test calls a
	// method that would dial either one. TEST-NET-1 (RFC 5737) addresses
	// stand in as self-evidently unreachable values.
	loopedBackendAddr := "192.0.2.1:0"
	oneShotBackendAddr := "192.0.2.2:0"

	_, err = client.Register(t.Context(), ynfb.NewRegisterRequest(oneShotServiceName, oneShotBackendAddr))
	require.NoError(t, err)

	heartbeat := operator.NewGatewayRegRunner(
		[]operator.GatewayConfig{{
			Name:     "test",
			Endpoint: xcfg.MustNonEmptyString(listener.Addr().String()),
		}},
		[]string{loopedServiceName},
		loopedBackendAddr,
		operator.WithGatewayRegInterval(100*time.Millisecond),
	)
	wg.Go(func() error {
		return heartbeat.Run(wgContext)
	})

	// Vacuity guard: both services must actually reach the registry as
	// sweeper-eligible external backends, otherwise the eviction and
	// survival assertions below would trivially hold for entries the
	// sweeper never considers.
	var firstLoopedLastSeenAt time.Time
	require.Eventually(t, func() bool {
		response, listErr := client.ListServices(t.Context(), ynfb.NewListServicesRequest())
		if listErr != nil {
			return false
		}

		loopedEntry, loopedFound := findRegisteredService(response, loopedServiceName)
		oneShotEntry, oneShotFound := findRegisteredService(response, oneShotServiceName)
		if !loopedFound || !oneShotFound {
			return false
		}
		if loopedEntry.Kind != ynfb.BackendKindBACKEND_KIND_EXTERNAL {
			return false
		}
		if oneShotEntry.Kind != ynfb.BackendKindBACKEND_KIND_EXTERNAL {
			return false
		}

		firstLoopedLastSeenAt = time.Unix(loopedEntry.LastSeenAt.Seconds, int64(loopedEntry.LastSeenAt.Nanos))
		return true
	}, 5*time.Second, 20*time.Millisecond, "both services must register as external backends before the eviction race begins")

	// Negative control: the one-shot registration is never refreshed, so
	// the sweeper must evict it once the TTL elapses. This also proves the
	// sweeper is alive and that at least one TTL window has passed.
	require.Eventually(t, func() bool {
		response, listErr := client.ListServices(t.Context(), ynfb.NewListServicesRequest())
		if listErr != nil {
			return false
		}
		_, found := findRegisteredService(response, oneShotServiceName)
		return !found
	}, 5*time.Second, 10*time.Millisecond, "sweeper must evict a one-shot registration once its TTL elapses")

	// Positive case: from the moment the one-shot control is gone, the
	// looped service must survive many further sweep ticks, because its
	// registration heartbeat keeps refreshing the last-seen timestamp.
	require.Never(t, func() bool {
		response, listErr := client.ListServices(ctx, ynfb.NewListServicesRequest())
		if listErr != nil {
			return true
		}
		_, found := findRegisteredService(response, loopedServiceName)
		return !found
	}, 1500*time.Millisecond, 5*time.Millisecond, "a service kept alive by the registration heartbeat must not be evicted by the sweeper")

	finalResponse, err := client.ListServices(t.Context(), ynfb.NewListServicesRequest())
	require.NoError(t, err)

	// Refresh, not a frozen entry: presence alone would also hold for an
	// entry the sweeper simply never examined, so the timestamp itself
	// must have advanced past the first observation.
	loopedEntry, found := findRegisteredService(finalResponse, loopedServiceName)
	require.True(t, found, "looped service must still be present at the end of the test")
	require.True(t, time.Unix(loopedEntry.LastSeenAt.Seconds, int64(loopedEntry.LastSeenAt.Nanos)).After(firstLoopedLastSeenAt),
		"looped service's last-seen timestamp must have advanced across sweeps, not stayed frozen")

	// The control stays gone, so the earlier eviction assertion cannot be
	// satisfied by a transient blip that later re-appears.
	_, oneShotStillFound := findRegisteredService(finalResponse, oneShotServiceName)
	require.False(t, oneShotStillFound, "one-shot registration must remain evicted")
}

func hasService(services []*ynfb.RegisteredBackendT, name string) bool {
	for _, service := range services {
		if service.Backend.Name == name {
			return true
		}
	}

	return false
}

// validateProbeGatewayService is a builtin Service that registers the probe
// service directly on the gateway's own gRPC server.
//
// It exercises the gateway's own validate interceptor chain.
type validateProbeGatewayService struct {
	probe *recordingValidateProbeServer
}

func (m *validateProbeGatewayService) Name() string     { return "validate-probe-builtin" }
func (m *validateProbeGatewayService) Endpoint() string { return "" }

func (m *validateProbeGatewayService) ServicesNames() []string {
	return []string{validateProbeServiceName}
}

func (m *validateProbeGatewayService) RegisterService(server *grpc.Server) {
	server.RegisterService(&validateProbeServiceDesc, m.probe)
}

// startValidateProbeGateway starts a gateway hosting the probe service
// through the given registration option, returning a client connection.
func startValidateProbeGateway(t *testing.T, serviceOption gateway.GatewayOption) *grpc.ClientConn {
	t.Helper()

	listener := NewTestListener(t)
	gw, err := gateway.NewGateway(gateway.DefaultConfig(), gateway.WithListener(listener), serviceOption)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// Test_Gateway_RejectsInvalidProbeUnary verifies that an invalid unary
// request to a builtin service never reaches the handler.
func Test_Gateway_RejectsInvalidProbeUnary(t *testing.T) {
	t.Parallel()

	probe := &recordingValidateProbeServer{}
	conn := startValidateProbeGateway(t, gateway.WithBuiltinService(&validateProbeGatewayService{probe: probe}))

	invokeErr := conn.Invoke(t.Context(), "/"+validateProbeServiceName+"/Unary", &wrapperspb.StringValue{}, &emptypb.Empty{})

	statusErr, ok := status.FromError(invokeErr)
	require.True(t, ok)
	require.Equal(t, codes.InvalidArgument, statusErr.Code())
	require.Equal(t, "value is required", statusErr.Message())
	require.False(t, probe.unaryCalled.Load(), "handler must not run for an invalid probe request")
}

// Test_Gateway_RejectsInvalidProbeStream verifies that an invalid streamed
// request to a builtin service never reaches the handler.
func Test_Gateway_RejectsInvalidProbeStream(t *testing.T) {
	t.Parallel()

	probe := &recordingValidateProbeServer{}
	conn := startValidateProbeGateway(t, gateway.WithBuiltinService(&validateProbeGatewayService{probe: probe}))

	stream, err := conn.NewStream(t.Context(), &grpc.StreamDesc{StreamName: "Stream", ServerStreams: true}, "/"+validateProbeServiceName+"/Stream")
	require.NoError(t, err)
	require.NoError(t, stream.SendMsg(&wrapperspb.StringValue{}))
	require.NoError(t, stream.CloseSend())

	recvErr := stream.RecvMsg(&emptypb.Empty{})
	statusErr, ok := status.FromError(recvErr)
	require.True(t, ok)
	require.Equal(t, codes.InvalidArgument, statusErr.Code())
	require.Equal(t, "value is required", statusErr.Message())
	require.False(t, probe.streamCalled.Load(), "handler must not run for an invalid probe request")
}

// Test_Gateway_ProxiedRPC_RejectsInvalidProbe verifies that an invalid
// request proxied to an in-process module never reaches the handler.
//
// The module's own interceptor observes the rejection, so the request
// crossed the gateway untouched and the module runner rejected it.
func Test_Gateway_ProxiedRPC_RejectsInvalidProbe(t *testing.T) {
	t.Parallel()

	probe := &recordingValidateProbeServer{}
	module := &validateProbeModuleService{probe: probe, observedCodes: make(chan codes.Code, 1)}

	conn := startValidateProbeGateway(t, gateway.WithService(module))

	// The runner registers the module asynchronously, so the call is retried
	// while the service is still unknown.
	var invokeErr error
	require.Eventually(t, func() bool {
		invokeErr = conn.Invoke(t.Context(), "/"+validateProbeServiceName+"/Unary", &wrapperspb.StringValue{}, &emptypb.Empty{})
		return status.Code(invokeErr) != codes.NotFound
	}, 5*time.Second, 50*time.Millisecond, "probe request did not reach the module")

	statusErr, ok := status.FromError(invokeErr)
	require.True(t, ok)
	require.Equal(t, codes.InvalidArgument, statusErr.Code())
	require.Equal(t, "value is required", statusErr.Message())
	require.False(t, probe.unaryCalled.Load(), "handler must not run for an invalid probe request")

	select {
	case observed := <-module.observedCodes:
		require.Equal(t, codes.InvalidArgument, observed, "module interceptor must observe the rejected request")
	case <-time.After(5 * time.Second):
		t.Fatal("module interceptor did not observe the request")
	}
}

// Test_Gateway_Register_TracksEndpointChanges verifies that a heartbeat
// renews a registration and moving it replaces the address in discovery.
func Test_Gateway_Register_TracksEndpointChanges(t *testing.T) {
	listener := NewTestListener(t)
	runGateway(t, gateway.DefaultConfig(), gateway.WithListener(listener))
	connection := dialGateway(t, listener.Addr().String(), insecure.NewCredentials())
	client := ynfb.NewGatewayClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	const name = "test.ExternalService"
	for _, tc := range []struct {
		endpoint string
		want     ynfb.RegistrationStatus
	}{
		{"127.0.0.1:9000", ynfb.RegistrationStatusREGISTRATION_STATUS_REGISTERED},
		{"127.0.0.1:9000", ynfb.RegistrationStatusREGISTRATION_STATUS_RENEWED},
		{"127.0.0.1:9001", ynfb.RegistrationStatusREGISTRATION_STATUS_UPDATED},
	} {
		response, err := client.Register(ctx, ynfb.NewRegisterRequest(name, tc.endpoint), grpc.WaitForReady(true))
		require.NoError(t, err)
		require.Equal(t, tc.want, response.Status())
		listing, err := client.ListServices(ctx, ynfb.NewListServicesRequest())
		require.NoError(t, err)
		entry, found := findRegisteredService(listing, name)
		require.True(t, found)
		require.Equal(t, tc.endpoint, entry.Backend.Endpoint)
		require.Equal(t, ynfb.BackendKindBACKEND_KIND_EXTERNAL, entry.Kind)
	}
}

// Test_GatewayService_Register_RejectsInvalidRequest verifies that malformed
// registration requests receive InvalidArgument before reaching the handler.
func Test_GatewayService_Register_RejectsInvalidRequest(t *testing.T) {
	t.Parallel()

	conn := startValidateProbeGateway(t, gateway.WithBuiltinService(&validateProbeGatewayService{
		probe: &recordingValidateProbeServer{},
	}))
	client := ynfb.NewGatewayClient(conn)

	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.RegisterRequestT{}).Pack(builder))
	cases := []struct {
		name    string
		request *xgrpc.FlatBuffer[ynfb.RegisterRequest]
		message string
	}{
		{
			name:    "missing backend",
			request: xgrpc.TakeFlatBuffer[ynfb.RegisterRequest](builder),
			message: "backend is required",
		},
		{
			name:    "empty backend name",
			request: ynfb.NewRegisterRequest("", "passthrough:test-endpoint"),
			message: "backend: name is required",
		},
		{
			name:    "empty backend endpoint",
			request: ynfb.NewRegisterRequest("svc.InvalidEndpoint", ""),
			message: "backend: endpoint is required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.Register(t.Context(), tc.request)
			statusErr, ok := status.FromError(err)
			require.True(t, ok)
			require.Equal(t, codes.InvalidArgument, statusErr.Code())
			require.Equal(t, tc.message, statusErr.Message())
		})
	}
}

// Test_Gateway_RejectsInvalidTokenUTF8 verifies that a structurally valid
// FlatBuffer with non-text token bytes fails request validation.
func Test_Gateway_RejectsInvalidTokenUTF8(t *testing.T) {
	t.Parallel()

	listener := NewTestListener(t)
	runGateway(t, gateway.DefaultConfig(), gateway.WithListener(listener))
	conn := dialGateway(t, listener.Addr().String(), insecure.NewCredentials())
	client := ynfb.NewAuthServiceClient(conn)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := client.IntrospectToken(ctx, ynfb.NewIntrospectTokenRequest("\xff"), grpc.WaitForReady(true))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// auditProbeServer returns a backend failure so proxy logs must retain its status.
type auditProbeServer struct{}

func (m *auditProbeServer) Probe(ctx context.Context, request *emptypb.Empty) (*emptypb.Empty, error) {
	return nil, status.Error(codes.FailedPrecondition, "operation rejected")
}

// newAuditSigner returns an ephemeral P-256 signer usable for SSH certificates.
func newAuditSigner(t *testing.T) ssh.Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	return signer
}

// signAuditToken binds a certificate identity to one RPC and timestamp.
func signAuditToken(t *testing.T, authority, signer ssh.Signer, method string) string {
	t.Helper()
	certificate := &ssh.Certificate{
		Key:             signer.PublicKey(),
		CertType:        ssh.UserCert,
		ValidPrincipals: []string{"verified-operator"},
		ValidAfter:      uint64(time.Now().Add(-time.Hour).Unix()),
		ValidBefore:     uint64(time.Now().Add(time.Hour).Unix()),
	}
	require.NoError(t, certificate.SignCert(rand.Reader, authority))
	token := sshcert.Token{
		Version:     1,
		Certificate: base64.StdEncoding.EncodeToString(certificate.Marshal()),
		Timestamp:   time.Now().UnixNano(),
		Nonce:       "audit-test-nonce",
		Method:      method,
	}
	signature, err := signer.Sign(rand.Reader, token.CanonicalSignedData())
	require.NoError(t, err)
	token.Signature = base64.StdEncoding.EncodeToString(ssh.Marshal(signature))
	payload, err := json.Marshal(token)
	require.NoError(t, err)
	return "sshcert " + base64.StdEncoding.EncodeToString(payload)
}

// Test_Gateway_Audit_LogsVerifiedAndAnonymousRPCOutcomes verifies that audit logs
// record verified or anonymous identities with the original RPC outcome.
//
// Account stores are absent and both built-in and proxy requests are exercised.
func Test_Gateway_Audit_LogsVerifiedAndAnonymousRPCOutcomes(t *testing.T) {
	authority := newAuditSigner(t)
	signer := newAuditSigner(t)
	trustPath := writeTestFile(t, "ssh-ca.pub", string(ssh.MarshalAuthorizedKey(authority.PublicKey())))
	config := gateway.DefaultConfig()
	require.NoError(t, yaml.Unmarshal([]byte("mode: audit\nauthenticators:\n  - type: sshcert\n    config:\n      ca_sources: ["+trustPath+"]\n"), &config.Auth))
	logCore, logs := observer.New(zap.DebugLevel)
	listener := NewTestListener(t)
	gatewayServer, err := gateway.NewGateway(config, gateway.WithListener(listener), gateway.WithLog(zap.New(logCore)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, gatewayServer.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gatewayServer.Run(ctx) })
	t.Cleanup(func() { cancel(); require.NoError(t, group.Wait()) })

	backendListener := NewTestListener(t)
	backend := grpc.NewServer()
	backend.RegisterService(&cancelProbeServiceDesc, &auditProbeServer{})
	go func() { _ = backend.Serve(backendListener) }()
	t.Cleanup(backend.Stop)
	connection, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := ynfb.NewGatewayClient(connection)
	request := ynfb.NewRegisterRequest(cancelProbeServiceName, backendListener.Addr().String())
	_, err = client.Register(t.Context(), request, grpc.WaitForReady(true))
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		kind     string
		verified bool
	}{
		{name: "signed trusted certificate", kind: "valid", verified: true},
		{name: "missing credential", kind: "missing"},
		{name: "unsupported credential", kind: "unsupported"},
		{name: "malformed credential", kind: "malformed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{ynfb.Gateway_ListServices_FullMethodName, cancelProbeFullMethod} {
				token := signAuditToken(t, authority, signer, method)
				switch tc.kind {
				case "missing":
					token = ""
				case "unsupported":
					token = "unsupported secret-credential"
				case "malformed":
					token = "sshcert !!!secret-credential"
				}
				callContext := metadata.NewOutgoingContext(t.Context(), metadata.Pairs("x-yanet-authentication", token))
				logs.TakeAll()
				if method == cancelProbeFullMethod {
					err = connection.Invoke(callContext, method, &emptypb.Empty{}, &emptypb.Empty{})
					require.Equal(t, codes.FailedPrecondition, status.Code(err))
				} else {
					_, err = client.ListServices(callContext, ynfb.NewListServicesRequest())
					require.NoError(t, err)
				}
				require.Eventually(t, func() bool {
					return logs.FilterField(zap.String("method", method)).FilterMessageSnippet("gRPC").FilterFieldKey("status").Len() == 1
				}, time.Second, time.Millisecond)
				entries := logs.FilterField(zap.String("method", method)).FilterFieldKey("status").All()
				require.Len(t, entries, 1)
				fields := entries[0].ContextMap()
				user, authMethod := "anonymous", "none"
				if tc.verified {
					user, authMethod = "verified-operator", "sshcert"
				}
				require.Equal(t, user, fields["user"])
				require.Equal(t, authMethod, fields["auth_method"])
				require.Equal(t, !tc.verified, fields["is_anonymous"])
				require.Contains(t, fields, "duration")
				require.Equal(t, status.Code(err).String(), fields["status"])
				for _, entry := range logs.All() {
					rendered := fmt.Sprint(entry.ContextMap())
					if token != "" {
						require.NotContains(t, rendered, token)
					}
					require.NotContains(t, rendered, "secret-credential")
				}
			}
		})
	}

	malformedCertificate := sshcert.Token{
		Version:     1,
		Certificate: base64.StdEncoding.EncodeToString(ssh.Marshal(struct{ Algorithm string }{"introspection-secret"})),
		Timestamp:   time.Now().UnixNano(),
		Nonce:       "audit-test-nonce",
		Method:      ynfb.AuthService_IntrospectToken_FullMethodName,
		Signature:   "unused",
	}
	malformedPayload, err := json.Marshal(malformedCertificate)
	require.NoError(t, err)
	authClient := ynfb.NewAuthServiceClient(connection)
	for _, tc := range []struct {
		token        string
		parsingError bool
	}{
		{token: "sshcert !!!introspection-secret"},
		{token: "unsupported introspection-secret"},
		{token: "sshcert " + base64.StdEncoding.EncodeToString(malformedPayload), parsingError: true},
	} {
		logs.TakeAll()
		_, err := authClient.IntrospectToken(t.Context(), ynfb.NewIntrospectTokenRequest(tc.token))
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		if tc.parsingError {
			require.ErrorContains(t, err, "ssh: unknown key algorithm: introspection-secret")
		}
		started := logs.FilterMessage("started gRPC execution").
			FilterField(zap.String("method", ynfb.AuthService_IntrospectToken_FullMethodName)).All()
		require.Len(t, started, 1)
		require.Equal(t, map[string]any{"value": "<redacted>"}, started[0].ContextMap()["request"])
		for _, entry := range logs.All() {
			require.NotContains(t, fmt.Sprint(entry.ContextMap()), "introspection-secret")
		}
	}
}

// Test_Gateway_HTTPProxy_AuthenticatesHeaderToken verifies that
// introspecting an HTTP call reports the principal of its token.
func Test_Gateway_HTTPProxy_AuthenticatesHeaderToken(t *testing.T) {
	t.Parallel()

	authority := newAuditSigner(t)
	signer := newAuditSigner(t)
	trustPath := writeTestFile(t, "ssh-ca.pub", string(ssh.MarshalAuthorizedKey(authority.PublicKey())))
	cfg := gateway.DefaultConfig()
	require.NoError(t, yaml.Unmarshal([]byte("mode: audit\nauthenticators:\n  - type: sshcert\n    config:\n      ca_sources: ["+trustPath+"]\n"), &cfg.Auth))
	httpListener := NewTestListener(t)
	cfg.Server.HTTP = &gateway.ListenerConfig{Endpoint: httpListener.Addr().String()}
	runGateway(t, cfg, gateway.WithListener(NewTestListener(t)), gateway.WithHTTPListener(httpListener))

	method := ynfb.AuthService_IntrospectToken_FullMethodName
	token := signAuditToken(t, authority, signer, method)
	url := "http://" + cfg.Server.HTTP.Endpoint + "/api" + method
	client := &http.Client{Timeout: 5 * time.Second}

	payload := introspectionBody()
	var body []byte
	var statusCode int
	require.Eventually(t, func() bool {
		request, requestErr := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
		if requestErr != nil {
			return false
		}
		request.Header.Set("Content-Type", "application/flatbuffers")
		request.Header.Set("X-Yanet-Authentication", token)

		response, postErr := client.Do(request)
		if postErr != nil {
			return false
		}
		defer func() { _ = response.Body.Close() }()

		body, postErr = io.ReadAll(response.Body)
		statusCode = response.StatusCode
		return postErr == nil
	}, 5*time.Second, 50*time.Millisecond, "HTTP proxy did not answer")
	require.Equal(t, http.StatusOK, statusCode, string(body))

	var response ynfb.IntrospectTokenResponse
	require.True(t, response.InitFlatBuffer(body))
	principal := response.Principal(nil)
	require.NotNil(t, principal)
	require.Equal(t, "verified-operator", string(principal.User()))
	require.Equal(t, "sshcert", string(principal.AuthMethod()))
}

// Test_Gateway_HTTPProxy_AuthorizesEveryBackendKind verifies that a caller
// the permissions do not cover never reaches a service over HTTP.
func Test_Gateway_HTTPProxy_AuthorizesEveryBackendKind(t *testing.T) {
	t.Parallel()

	operatorToken := "basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret"))
	for _, kind := range []struct {
		name string
		kind gateway.BackendKind
	}{
		{name: "framework service", kind: gateway.BackendKindBuiltin},
		{name: "in-process module", kind: gateway.BackendKindInProcess},
		{name: "external operator", kind: gateway.BackendKindExternal},
	} {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()

			ca := tlscert.NewCA(t)
			server := ca.IssueServer(t, "127.0.0.1")
			httpListener, httpsListener := NewTestListener(t), NewTestListener(t)
			httpAddress, httpsAddress := httpListener.Addr().String(), httpsListener.Addr().String()
			cfg := gateway.DefaultConfig()
			cfg.Auth = newX509AuthConfig(t, ca)
			cfg.Server.HTTP = &gateway.ListenerConfig{
				Endpoint: httpAddress,
				TLS:      newTLSListenerConfig(t, httpsAddress, server.CertFile, server.KeyFile),
			}

			health := &countingHealthService{}
			listener := NewTestListener(t)
			options := []gateway.GatewayOption{
				gateway.WithListener(listener),
				gateway.WithHTTPListener(httpListener),
				gateway.WithHTTPSListener(httpsListener),
			}
			switch kind.kind {
			case gateway.BackendKindBuiltin:
				options = append(options, gateway.WithBuiltinService(health))
			case gateway.BackendKindInProcess:
				options = append(options, gateway.WithService(health))
			}
			runGateway(t, cfg, options...)

			if kind.kind == gateway.BackendKindExternal {
				backendListener := NewTestListener(t)
				backend := grpc.NewServer()
				grpc_health_v1.RegisterHealthServer(backend, health)
				go func() { _ = backend.Serve(backendListener) }()
				t.Cleanup(backend.Stop)

				connection, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
				require.NoError(t, err)
				t.Cleanup(func() { _ = connection.Close() })
				registerContext := metadata.AppendToOutgoingContext(t.Context(), "x-yanet-authentication", operatorToken)
				request := ynfb.NewRegisterRequest(grpc_health_v1.Health_ServiceDesc.ServiceName, backendListener.Addr().String())
				_, err = ynfb.NewGatewayClient(connection).Register(registerContext, request, grpc.WaitForReady(true))
				require.NoError(t, err)
			}

			method := "/api" + grpc_health_v1.Health_Check_FullMethodName
			for _, tc := range []struct {
				name         string
				url          string
				token        string
				certificates []tls.Certificate
				status       int
			}{
				{name: "anonymous over plaintext", url: "http://" + httpAddress + method, status: http.StatusForbidden},
				{name: "operator token over plaintext", url: "http://" + httpAddress + method, token: operatorToken, status: http.StatusOK},
				{
					name:         "trusted certificate over https",
					url:          "https://" + httpsAddress + method,
					certificates: []tls.Certificate{ca.IssueClient(t, "route-operator").Certificate},
					status:       http.StatusOK,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					client := &http.Client{
						Transport: &http.Transport{
							TLSClientConfig: &tls.Config{
								RootCAs:      ca.Pool(),
								Certificates: tc.certificates,
								MinVersion:   tls.VersionTLS12,
							},
							ForceAttemptHTTP2: true,
						},
						Timeout: 5 * time.Second,
					}
					before := health.checks.Load()

					var body []byte
					var statusCode int
					require.Eventually(t, func() bool {
						request, requestErr := http.NewRequest(http.MethodPost, tc.url, strings.NewReader("{}"))
						if requestErr != nil {
							return false
						}
						request.Header.Set("Content-Type", "application/json")
						if tc.token != "" {
							request.Header.Set("X-Yanet-Authentication", tc.token)
						}

						response, postErr := client.Do(request)
						if postErr != nil {
							return false
						}
						defer func() { _ = response.Body.Close() }()

						body, postErr = io.ReadAll(response.Body)
						statusCode = response.StatusCode
						return postErr == nil && statusCode != http.StatusServiceUnavailable
					}, 5*time.Second, 50*time.Millisecond, "HTTP proxy did not reach the service")

					require.Equal(t, tc.status, statusCode, string(body))
					wantChecks := before
					if tc.status == http.StatusOK {
						wantChecks++
					}
					require.Equal(t, wantChecks, health.checks.Load())
				})
			}
		})
	}
}

// Test_Gateway_HTTPProxy_KeepsLoopbackWhenTakeoverIsRejected verifies that
// the gateway's own services stay reachable over gRPC and HTTP when an
// external registration attempts to take their names over.
//
// Every such registration is rejected: a name's hosting kind is fixed at
// registration, so the loopback entries keep serving both surfaces.
func Test_Gateway_HTTPProxy_KeepsLoopbackWhenTakeoverIsRejected(t *testing.T) {
	t.Parallel()

	httpListener := NewTestListener(t)
	httpAddress := httpListener.Addr().String()
	cfg := gateway.DefaultConfig()
	listener := NewTestListener(t)
	runGateway(t, cfg, gateway.WithListener(listener), gateway.WithHTTPListener(httpListener))

	connection, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })
	client := ynfb.NewGatewayClient(connection)
	foreignEndpoint := NewTestListener(t).Addr().String()
	for _, service := range []string{
		ynfb.Gateway_ServiceDesc.ServiceName,
		ynfb.AuthService_ServiceDesc.ServiceName,
		ynfb.ReadinessService_ServiceDesc.ServiceName,
		ynfb.MetricsService_ServiceDesc.ServiceName,
		ynfb.PortMetricsService_ServiceDesc.ServiceName,
	} {
		_, err := client.Register(t.Context(), ynfb.NewRegisterRequest(service, foreignEndpoint), grpc.WaitForReady(true))
		require.Equal(t, codes.PermissionDenied, status.Code(err), "takeover of %s must be rejected", service)
	}

	response, err := client.ListServices(t.Context(), ynfb.NewListServicesRequest())
	require.NoError(t, err, "the gateway service must keep serving after rejected takeovers")
	require.NotEmpty(t, response.UnPack().Services)

	httpClient := &http.Client{Timeout: 5 * time.Second}
	requireHTTPListServices(t, httpClient, "http://"+httpAddress)
}

// startEnforcingHTTPGateway runs a gateway enforcing the x509 test policy
// and returns its HTTP base URL, once it answers, and its gRPC address.
//
// Both listeners are plaintext.
func startEnforcingHTTPGateway(t *testing.T) (string, string) {
	t.Helper()

	ca := tlscert.NewCA(t)
	server := ca.IssueServer(t, "127.0.0.1")
	httpListener, httpsListener := NewTestListener(t), NewTestListener(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	cfg.Server.HTTP = &gateway.ListenerConfig{
		Endpoint: httpListener.Addr().String(),
		TLS:      newTLSListenerConfig(t, httpsListener.Addr().String(), server.CertFile, server.KeyFile),
	}
	grpcListener := NewTestListener(t)
	runGateway(t, cfg,
		gateway.WithListener(grpcListener),
		gateway.WithHTTPListener(httpListener),
		gateway.WithHTTPSListener(httpsListener),
	)

	url := "http://" + httpListener.Addr().String()
	requireHTTPListServices(t, &http.Client{Timeout: 5 * time.Second}, url)

	return url, grpcListener.Addr().String()
}

// Test_Gateway_HTTPProxy_RefusesCallBeforeItsBody verifies that an HTTP call
// its caller may not make is answered before its body arrives.
func Test_Gateway_HTTPProxy_RefusesCallBeforeItsBody(t *testing.T) {
	t.Parallel()

	url, _ := startEnforcingHTTPGateway(t)

	// The body never arrives; past the wait it fails, so a gateway that reads
	// it first fails the call instead of hanging.
	body, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = writer.CloseWithError(ctx.Err()) })
	defer stop()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/api"+ynfb.Gateway_Register_FullMethodName, body)
	require.NoError(t, err)

	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	require.Equal(t, http.StatusForbidden, response.StatusCode)
}

// Test_Gateway_HTTPProxy_BoundsAnonymousBody verifies that an anonymous HTTP
// call may send a body of a mebibyte at most, an authenticated one more.
//
// The bound holds while authentication is enforced.
func Test_Gateway_HTTPProxy_BoundsAnonymousBody(t *testing.T) {
	t.Parallel()

	url, _ := startEnforcingHTTPGateway(t)
	body := append(listServicesBody(), make([]byte, 1<<20)...)

	for _, tc := range []struct {
		name   string
		token  string
		status int
	}{
		{name: "anonymous caller", status: http.StatusRequestEntityTooLarge},
		{name: "authenticated caller", token: "basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret")), status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			request, err := http.NewRequest(http.MethodPost, url+"/api"+ynfb.Gateway_ListServices_FullMethodName, bytes.NewReader(body))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/flatbuffers")
			if tc.token != "" {
				request.Header.Set("X-Yanet-Authentication", tc.token)
			}

			response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, tc.status, response.StatusCode)
		})
	}
}

// Test_Gateway_HTTPProxy_CountsRefusedCall verifies that an HTTP call refused
// before its body is read is still counted as handled with its code.
func Test_Gateway_HTTPProxy_CountsRefusedCall(t *testing.T) {
	t.Parallel()

	url, grpcAddress := startEnforcingHTTPGateway(t)
	response, err := http.Post(url+"/api"+ynfb.Gateway_Register_FullMethodName, "application/flatbuffers", http.NoBody)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusForbidden, response.StatusCode)

	conn := dialGateway(t, grpcAddress, insecure.NewCredentials())
	token := "basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret"))
	ctx := metadata.AppendToOutgoingContext(t.Context(), "x-yanet-authentication", token)
	snapshot, err := ynfb.NewMetricsServiceClient(conn).GetMetrics(ctx, metricsfb.NewRequest())
	require.NoError(t, err)

	want := map[string]string{
		"grpc_type":    "unary",
		"grpc_service": ynfb.Gateway_ServiceDesc.ServiceName,
		"grpc_method":  "Register",
		"grpc_code":    codes.PermissionDenied.String(),
	}
	require.True(t, slices.ContainsFunc(metricstest.Samples(snapshot), func(metric metrics.Sample) bool {
		if metric.Name != "grpc_server_handled_total" || len(metric.Labels) != len(want) {
			return false
		}
		for _, label := range metric.Labels {
			if want[label.Name] != label.Value {
				return false
			}
		}
		return metric.Counter == 1
	}), "no handled series %v counting the refusal", want)
}

// flatBuffersProbe hosts both formats on the same backend connection.
type flatBuffersProbe struct {
	healthService
	received atomic.Int32
	canceled chan error
}

func (m *flatBuffersProbe) ServicesNames() []string {
	return append(m.healthService.ServicesNames(), messages.Probe_ServiceDesc.ServiceName)
}

func (m *flatBuffersProbe) RegisterService(server *grpc.Server) {
	m.healthService.RegisterService(server)
	messages.RegisterProbeServer(server, m)
}

func (m *flatBuffersProbe) Lookup(
	ctx context.Context,
	request *messages.Request,
) (*xgrpc.FlatBuffer[messages.Response], error) {
	m.received.Add(1)
	trailer := metadata.MD{}
	trailer.Set("trace", metadata.ValueFromIncomingContext(ctx, "trace")...)
	if err := grpc.SetTrailer(ctx, trailer); err != nil {
		return nil, err
	}
	return flatBuffersResponse(uint64(len(request.Root(nil).Name()))), nil
}

func (m *flatBuffersProbe) Watch(
	request *messages.Request,
	stream grpc.ServerStreamingServer[xgrpc.FlatBuffer[messages.Response]],
) error {
	if err := stream.Send(flatBuffersResponse(uint64(len(request.Root(nil).Name())))); err != nil {
		return err
	}
	<-stream.Context().Done()
	m.canceled <- stream.Context().Err()
	return stream.Context().Err()
}

func (m *flatBuffersProbe) Write(
	stream grpc.ClientStreamingServer[messages.Request, xgrpc.FlatBuffer[messages.Response]],
) error {
	var total uint64
	for {
		request, err := stream.Recv()
		if err == io.EOF {
			return stream.SendAndClose(flatBuffersResponse(total))
		}
		if err != nil {
			return err
		}
		m.received.Add(1)
		total += uint64(len(request.Root(nil).Name()))
	}
}

func (m *flatBuffersProbe) Exchange(
	stream grpc.BidiStreamingServer[messages.Request, xgrpc.FlatBuffer[messages.Response]],
) error {
	for {
		request, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := stream.Send(flatBuffersResponse(uint64(len(request.Root(nil).Name())))); err != nil {
			return err
		}
	}
}

// flatBuffersRequest builds a request with one named node.
func flatBuffersRequest(name string) *xgrpc.FlatBuffer[messages.Request] {
	builder := flatbuffers.NewBuilder(64)
	label := builder.CreateString(name)
	messages.NodeStart(builder)
	messages.NodeAddName(builder, label)
	node := messages.NodeEnd(builder)
	messages.RequestStart(builder)
	messages.RequestAddRoot(builder, node)
	messages.FinishRequestBuffer(builder, messages.RequestEnd(builder))
	return xgrpc.TakeFlatBuffer[messages.Request](builder)
}

// flatBuffersResponse builds a response containing one total value.
func flatBuffersResponse(value uint64) *xgrpc.FlatBuffer[messages.Response] {
	builder := flatbuffers.NewBuilder(64)
	messages.TotalStart(builder)
	messages.TotalAddValue(builder, value)
	total := messages.TotalEnd(builder)
	messages.ResponseStart(builder)
	messages.ResponseAddTotal(builder, total)
	messages.FinishResponseBuffer(builder, messages.ResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[messages.Response](builder)
}

// Test_Gateway_FlatBuffers_MixedCalls verifies that one connection alternates
// between both formats and checks access before dispatching a request.
func Test_Gateway_FlatBuffers_MixedCalls(t *testing.T) {
	for _, tc := range []struct {
		name string
		host func(gateway.Service) gateway.GatewayOption
	}{
		{name: "built-in service", host: gateway.WithBuiltinService},
		{name: "in-process backend", host: gateway.WithService},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &flatBuffersProbe{canceled: make(chan error, 1)}
			authority := tlscert.NewCA(t)
			config := gateway.DefaultConfig()
			config.Auth = newX509AuthConfig(t, authority)
			address := startX509Gateway(t, authority, config, tc.host(service))
			connection := dialGateway(t, address, newClientTLSCredentials(authority.Pool()))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.Eventually(t, func() bool {
				list, err := ynfb.NewGatewayClient(connection).ListServices(ctx, ynfb.NewListServicesRequest())
				return err == nil && hasService(list.UnPack().Services, messages.Probe_ServiceDesc.ServiceName)
			}, 5*time.Second, 10*time.Millisecond)

			client := messages.NewProbeClient(connection)
			request := flatBuffersRequest("edge")
			_, err := client.Lookup(ctx, request)
			require.Equal(t, codes.PermissionDenied, status.Code(err))
			require.Zero(t, service.received.Load())

			token := "basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret"))
			callContext := metadata.AppendToOutgoingContext(ctx, "x-yanet-authentication", token, "trace", "edge")
			health := grpc_health_v1.NewHealthClient(connection)
			for range 2 {
				check, err := health.Check(callContext, &grpc_health_v1.HealthCheckRequest{})
				require.NoError(t, err)
				require.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, check.GetStatus())

				var header, trailer metadata.MD
				response, err := client.Lookup(callContext, request,
					grpc.Header(&header), grpc.Trailer(&trailer), grpc.UseCompressor(xgrpc.ZstdName),
				)
				require.NoError(t, err)
				require.Equal(t, uint64(4), response.Total(nil).Value())
				require.Equal(t, []string{"application/grpc+flatbuffers"}, header.Get("content-type"))
				require.Equal(t, []string{"edge"}, trailer.Get("trace"))
			}
		})
	}
}

// Test_Gateway_FlatBuffers_ProxiedStreams verifies that a registered backend
// receives both stream directions and observes cancellation after a reply.
func Test_Gateway_FlatBuffers_ProxiedStreams(t *testing.T) {
	service := &flatBuffersProbe{canceled: make(chan error, 1)}
	backendListener := NewTestListener(t)
	backend := grpc.NewServer()
	service.RegisterService(backend)
	go func() { _ = backend.Serve(backendListener) }()
	t.Cleanup(backend.Stop)

	listener := NewTestListener(t)
	runGateway(t, gateway.DefaultConfig(), gateway.WithListener(listener))
	connection := dialGateway(t, listener.Addr().String(), insecure.NewCredentials())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	registration := ynfb.NewRegisterRequest(messages.Probe_ServiceDesc.ServiceName, backendListener.Addr().String())
	_, err := ynfb.NewGatewayClient(connection).Register(ctx, registration, grpc.WaitForReady(true))
	require.NoError(t, err)
	client := messages.NewProbeClient(connection)

	write, err := client.Write(ctx)
	require.NoError(t, err)
	require.NoError(t, write.Send(flatBuffersRequest("edge")))
	require.NoError(t, write.Send(flatBuffersRequest("a")))
	response, err := write.CloseAndRecv()
	require.NoError(t, err)
	require.Equal(t, uint64(5), response.Total(nil).Value())

	exchange, err := client.Exchange(ctx)
	require.NoError(t, err)
	require.NoError(t, exchange.Send(flatBuffersRequest("edge")))
	response, err = exchange.Recv()
	require.NoError(t, err)
	require.Equal(t, uint64(4), response.Total(nil).Value())
	require.NoError(t, exchange.CloseSend())
	_, err = exchange.Recv()
	require.ErrorIs(t, err, io.EOF)

	watchContext, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	watch, err := client.Watch(watchContext, flatBuffersRequest("edge"))
	require.NoError(t, err)
	response, err = watch.Recv()
	require.NoError(t, err)
	require.Equal(t, uint64(4), response.Total(nil).Value())
	stopWatch()
	select {
	case err := <-service.canceled:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("backend never observed stream cancellation")
	}

	// A malformed second element must not reach the handler.
	builder := flatbuffers.NewBuilder(32)
	messages.RequestStart(builder)
	messages.FinishRequestBuffer(builder, messages.RequestEnd(builder))
	invalid := xgrpc.TakeFlatBuffer[messages.Request](builder)
	before := service.received.Load()
	write, err = client.Write(ctx)
	require.NoError(t, err)
	require.NoError(t, write.Send(flatBuffersRequest("first")))
	require.NoError(t, write.Send(invalid))
	_, err = write.CloseAndRecv()
	require.Equal(t, codes.Internal, status.Code(err))
	require.Equal(t, before+1, service.received.Load())
}
