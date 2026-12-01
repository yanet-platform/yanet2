package bundle_test

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	commonxgrpc "github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// healthMethods are the five health RPCs the fixture backend answers.
var healthMethods = []string{
	"OpenHealthStream",
	"SubmitHealthView",
	"SubmitHealthDelta",
	"HeartbeatHealth",
	"GetHealthOutcome",
}

// recordedCall is one health request that reached the backend.
type recordedCall struct {
	method   string
	identity l3b.ResolvedIdentity
}

// recordingBackend answers the five health calls and records the identity the
// service resolved for each. Any other call reaches the nil embedded
// interface and fails the test by panicking.
type recordingBackend struct {
	l3b.BackendV2

	mu    sync.Mutex
	calls []recordedCall
}

// record appends one reached call.
func (m *recordingBackend) record(method string, identity l3b.ResolvedIdentity) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.calls = append(m.calls, recordedCall{method: method, identity: identity})
}

// calls returns the calls that reached the backend.
func (m *recordingBackend) recorded() []recordedCall {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]recordedCall(nil), m.calls...)
}

// OpenHealthStream records the call.
func (m *recordingBackend) OpenHealthStream(
	_ context.Context,
	identity l3b.ResolvedIdentity,
	_ *l3bpb.OpenHealthStreamRequest,
) (*l3bpb.OpenHealthStreamResponse, error) {
	m.record("OpenHealthStream", identity)

	return &l3bpb.OpenHealthStreamResponse{}, nil
}

// SubmitHealthView records the call.
func (m *recordingBackend) SubmitHealthView(
	_ context.Context,
	identity l3b.ResolvedIdentity,
	_ *l3bpb.SubmitHealthViewRequest,
) (*l3bpb.SubmitHealthViewResponse, error) {
	m.record("SubmitHealthView", identity)

	return &l3bpb.SubmitHealthViewResponse{}, nil
}

// SubmitHealthDelta records the call.
func (m *recordingBackend) SubmitHealthDelta(
	_ context.Context,
	identity l3b.ResolvedIdentity,
	_ *l3bpb.SubmitHealthDeltaRequest,
) (*l3bpb.SubmitHealthDeltaResponse, error) {
	m.record("SubmitHealthDelta", identity)

	return &l3bpb.SubmitHealthDeltaResponse{}, nil
}

// HeartbeatHealth records the call.
func (m *recordingBackend) HeartbeatHealth(
	_ context.Context,
	identity l3b.ResolvedIdentity,
	_ *l3bpb.HeartbeatHealthRequest,
) (*l3bpb.HeartbeatHealthResponse, error) {
	m.record("HeartbeatHealth", identity)

	return &l3bpb.HeartbeatHealthResponse{}, nil
}

// GetHealthOutcome records the call.
func (m *recordingBackend) GetHealthOutcome(
	_ context.Context,
	identity l3b.ResolvedIdentity,
	_ *l3bpb.GetHealthOutcomeRequest,
) (*l3bpb.GetHealthOutcomeResponse, error) {
	m.record("GetHealthOutcome", identity)

	return &l3bpb.GetHealthOutcomeResponse{}, nil
}

// writeFile writes content under the test's temporary directory.
func writeFile(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

// healthServer runs the v2 service on a loopback TLS listener with the
// production admission interceptor and returns the address to dial.
//
// The listener mirrors the gateway's gRPC TLS listener: TLS 1.2 at least, no
// session tickets, and a client certificate verified against the CA pool when
// the client sends one. The unary chain is the gateway's: compression, the
// production admission interceptor with the admitting manager, then request
// validation. The v2 service is registered here, in a test, and never in a
// shipping gateway.
func healthServer(
	t *testing.T,
	ca *tlscert.CA,
	manager *auth.Manager,
	backend *recordingBackend,
) string {
	t.Helper()

	server := ca.IssueServer(t, "127.0.0.1")
	// The client pool comes from the same manager the interceptor admits
	// with, so the listener trusts exactly the authorities the enabled
	// authenticator does.
	clientCAs := manager.ClientCAs()
	require.NotNil(t, clientCAs, "the x509 authenticator supplies a client CA pool")
	config := &tls.Config{
		Certificates:           []tls.Certificate{server.Certificate},
		MinVersion:             tls.VersionTLS12,
		SessionTicketsDisabled: true,
		ClientAuth:             tls.VerifyClientCertIfGiven,
		ClientCAs:              clientCAs,
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	service := l3b.NewServiceV2(backend, bundle.NewL3BIdentityResolver(manager))
	grpcServer := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(config)),
		grpc.ChainUnaryInterceptor(
			commonxgrpc.ResponseCompressionUnaryInterceptor(),
			auth.UnaryServerInterceptor(manager, zap.NewNop()),
			commonxgrpc.ValidateUnaryInterceptor(),
		),
	)
	service.RegisterService(grpcServer)

	serveErrors := make(chan error, 1)
	go func() { serveErrors <- grpcServer.Serve(listener) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		if err := <-serveErrors; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("health server: %v", err)
		}
	})

	return listener.Addr().String()
}

// dialHealth opens a TLS client to address, trusting ca and presenting the
// given client certificates.
func dialHealth(
	t *testing.T,
	address string,
	ca *tlscert.CA,
	certificates ...tls.Certificate,
) l3bpb.L3BServiceClient {
	t.Helper()

	creds := credentials.NewTLS(&tls.Config{
		RootCAs:      ca.Pool(),
		ServerName:   "127.0.0.1",
		Certificates: certificates,
		MinVersion:   tls.VersionTLS12,
	})
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(creds))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return l3bpb.NewL3BServiceClient(conn)
}

// healthContext is the context every health request carries.
func healthContext() *l3bpb.HealthContext {
	return &l3bpb.HealthContext{
		AssignmentId:   []byte("assignment"),
		ActivationId:   []byte("activation"),
		StreamId:       []byte("stream"),
		Seq:            1,
		ConfigRevision: []byte("revision"),
	}
}

// evidence is one well-formed checker record.
func evidence() *l3bpb.CheckerEvidence {
	success := true
	return &l3bpb.CheckerEvidence{
		Vs: &l3bpb.ObjectRef{
			Name:        "vs-a",
			Incarnation: binary.BigEndian.AppendUint64(nil, 1),
		},
		Real: &l3bpb.RealRef{
			Key: &l3bpb.RealKey{
				DestinationAddress: []byte{10, 0, 0, 1},
			},
			Incarnation: binary.BigEndian.AppendUint64(nil, 2),
		},
		CheckerId:        []byte{3},
		ProbeId:          []byte{4},
		ProbeStartedMs:   1,
		ProbeCompletedMs: 1,
		Success:          &success,
	}
}

// callHealth runs all five health calls and returns the first error.
func callHealth(ctx context.Context, client l3bpb.L3BServiceClient) error {
	if _, err := client.OpenHealthStream(ctx, &l3bpb.OpenHealthStreamRequest{
		AssignmentId: []byte("assignment"),
		ActivationId: []byte("activation"),
	}); err != nil {
		return err
	}
	if _, err := client.SubmitHealthView(ctx, &l3bpb.SubmitHealthViewRequest{
		Context: healthContext(),
		Checks:  []*l3bpb.CheckerEvidence{evidence()},
	}); err != nil {
		return err
	}
	if _, err := client.SubmitHealthDelta(ctx, &l3bpb.SubmitHealthDeltaRequest{
		Context: healthContext(),
		Checks:  []*l3bpb.CheckerEvidence{evidence()},
	}); err != nil {
		return err
	}
	if _, err := client.HeartbeatHealth(ctx, &l3bpb.HeartbeatHealthRequest{
		Context: healthContext(),
	}); err != nil {
		return err
	}
	_, err := client.GetHealthOutcome(ctx, &l3bpb.GetHealthOutcomeRequest{
		Context: healthContext(),
	})

	return err
}

// Test_ServiceV2_Health_AdmissionOverTLS verifies the health authority chain
// over a real TLS handshake on loopback: the gateway's admission interceptor
// admits a verified certificate, the resolver is built from that same manager,
// and the five health RPCs either reach the fixture backend with the resolved
// account or are refused before the backend sees them.
func Test_ServiceV2_Health_AdmissionOverTLS(t *testing.T) {
	const login = "l3b-operator"

	ca := tlscert.NewCA(t)
	identitiesPath := writeFile(t, "identities.yaml",
		"identities:\n  - username: "+login+"\n    groups: [operators]\n")
	permissionsPath := writeFile(t, "permissions.yaml",
		"permissions:\n  groups:\n    - name: operators\n      permissions:\n"+
			"        - \"/"+l3bpb.L3BService_ServiceDesc.ServiceName+"/*\"\n")

	newManager := func(t *testing.T, identities, permissions string) *auth.Manager {
		t.Helper()

		config := authConfig(t, auth.ModeEnabled, ca, identities, permissions)
		manager, err := auth.NewManager(&config)
		require.NoError(t, err)
		require.True(t, manager.ResolvesCredentials())

		return manager
	}

	t.Run("a verified certificate reaches the backend on all five calls", func(t *testing.T) {
		manager := newManager(t, identitiesPath, permissionsPath)
		clientCertificate := ca.IssueClient(t, login)

		backend := &recordingBackend{}
		address := healthServer(t, ca, manager, backend)
		client := dialHealth(t, address, ca, clientCertificate.Certificate)

		require.NoError(t, callHealth(t.Context(), client))

		calls := backend.recorded()
		require.Len(t, calls, len(healthMethods))
		for idx, call := range calls {
			require.Equal(t, healthMethods[idx], call.method)
			require.Equal(t, login, call.identity.Username)
			require.Equal(t, l3b.AuthMethodX509, call.identity.AuthMethod)
			require.False(t, call.identity.Anonymous)
		}
	})

	t.Run("a caller without a certificate never reaches the backend", func(t *testing.T) {
		manager := newManager(t, identitiesPath, permissionsPath)

		backend := &recordingBackend{}
		address := healthServer(t, ca, manager, backend)
		client := dialHealth(t, address, ca)

		// The listener asks for a certificate but does not require one, as
		// the gateway's does, so the call is admitted anonymously and the
		// method permission denies it. Either refusal happens before the
		// service, which is what keeps an unauthentic caller out of the CP.
		err := callHealth(t.Context(), client)
		require.Contains(t,
			[]codes.Code{codes.Unauthenticated, codes.PermissionDenied},
			status.Code(err), "%v", err,
		)
		require.Empty(t, backend.recorded())
	})

	t.Run("a certificate of another authority fails the handshake", func(t *testing.T) {
		manager := newManager(t, identitiesPath, permissionsPath)

		stranger := tlscert.NewCA(t)
		foreignCertificate := stranger.IssueClient(t, login)

		backend := &recordingBackend{}
		address := healthServer(t, ca, manager, backend)
		client := dialHealth(t, address, ca, foreignCertificate.Certificate)

		// The server verifies the presented chain against the manager's pool,
		// so the connection fails during the handshake and the RPC never
		// reaches admission. A TLS 1.3 client finishes its side before the
		// server rejects the client certificate and only sees the alert on the
		// first record, so this dial pins 1.2 to observe the refusal here.
		_, handshakeErr := tls.Dial("tcp", address, &tls.Config{
			RootCAs:      ca.Pool(),
			ServerName:   "127.0.0.1",
			Certificates: []tls.Certificate{foreignCertificate.Certificate},
			MinVersion:   tls.VersionTLS12,
			MaxVersion:   tls.VersionTLS12,
		})
		require.ErrorContains(t, handshakeErr, "certificate")

		// Over the negotiated default the same refusal surfaces as a broken
		// connection, and the backend still records nothing.
		require.Error(t, callHealth(t.Context(), client))
		require.Empty(t, backend.recorded())
	})

	t.Run("a verified certificate of an unknown account is refused", func(t *testing.T) {
		// The provider knows another account, so this certificate verifies
		// and its name does not resolve.
		otherIdentities := writeFile(t, "identities.yaml",
			"identities:\n  - username: someone-else\n    groups: [operators]\n")
		manager := newManager(t, otherIdentities, permissionsPath)
		clientCertificate := ca.IssueClient(t, login)

		backend := &recordingBackend{}
		address := healthServer(t, ca, manager, backend)
		client := dialHealth(t, address, ca, clientCertificate.Certificate)

		err := callHealth(t.Context(), client)
		require.Equal(t, codes.Unauthenticated, status.Code(err), "%v", err)
		require.Empty(t, backend.recorded())
	})

	t.Run("a resolved account without the method permission is refused", func(t *testing.T) {
		// The account resolves, but the only granted method is another one.
		restricted := writeFile(t, "permissions.yaml",
			"permissions:\n  groups:\n    - name: operators\n      permissions:\n"+
				"        - \"/"+l3bpb.L3BService_ServiceDesc.ServiceName+"/GetHealthOutcome\"\n")
		manager := newManager(t, identitiesPath, restricted)
		clientCertificate := ca.IssueClient(t, login)

		backend := &recordingBackend{}
		address := healthServer(t, ca, manager, backend)
		client := dialHealth(t, address, ca, clientCertificate.Certificate)

		_, err := client.OpenHealthStream(t.Context(), &l3bpb.OpenHealthStreamRequest{
			AssignmentId: []byte("assignment"),
			ActivationId: []byte("activation"),
		})
		require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
		require.Empty(t, backend.recorded())

		// The negative must fail on the permission, not on a broken chain:
		// the method the record does allow still reaches the backend.
		_, err = client.GetHealthOutcome(t.Context(), &l3bpb.GetHealthOutcomeRequest{
			Context: healthContext(),
		})
		require.NoError(t, err)
		require.Len(t, backend.recorded(), 1)
		require.Equal(t, "GetHealthOutcome", backend.recorded()[0].method)
	})
}
