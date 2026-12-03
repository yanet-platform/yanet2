package bundle_test

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	commonxgrpc "github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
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

// healthGateway runs a TLS-only gateway with one direct v2 service.
func healthGateway(
	t *testing.T,
	ca *tlscert.CA,
	authentication auth.Config,
	backend *recordingBackend,
) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	address := listener.Addr().String()

	server := ca.IssueServer(t, "127.0.0.1")
	config := gateway.DefaultConfig()
	config.Auth = authentication
	config.Server = gateway.ServerConfig{
		GRPC: &gateway.ListenerConfig{
			TLS: &gateway.TLSListenerConfig{
				Endpoint: xcfg.MustNonEmptyString(address),
				TLSConfig: gateway.TLSConfig{
					KeyPairs: []commonxgrpc.KeyPairConfig{
						tlscert.FileKeyPair(t, server.CertFile, server.KeyFile),
					},
				},
			},
		},
	}
	factoryCalls := 0
	proxy, err := gateway.NewGateway(
		config,
		gateway.WithTLSListener(listener),
		gateway.WithBuiltinServiceFactory(func(authority gateway.IdentityAuthority) (gateway.Service, error) {
			factoryCalls++
			return l3b.NewServiceV2(backend, bundle.NewL3BIdentityResolver(authority)), nil
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, proxy.Close()) })
	require.Equal(t, 1, factoryCalls)

	ctx, cancel := context.WithCancel(t.Context())
	var wg errgroup.Group
	wg.Go(func() error { return proxy.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, wg.Wait())
	})

	return address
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
	return &l3bpb.CheckerEvidence{
		Vs: &l3bpb.ObjectRef{
			Name:        "vs-a",
			Incarnation: []byte{1},
		},
		Real: &l3bpb.RealRef{
			Key: &l3bpb.RealKey{
				DestinationAddress: []byte{10, 0, 0, 1},
			},
			Incarnation: []byte{2},
		},
		CheckerId: []byte{3},
		ProbeId:   []byte{4},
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

// Test_ServiceV2_Health_AdmissionOverTLS verifies that a direct Gateway
// factory preserves the authenticated account on all five health calls.
func Test_ServiceV2_Health_AdmissionOverTLS(t *testing.T) {
	const login = "l3b-operator"

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	ca := tlscert.NewCA(t)
	identitiesPath := writeFile(t, "identities.yaml",
		"identities:\n  - username: "+login+"\n    groups: [operators]\n")
	permissionsPath := writeFile(t, "permissions.yaml",
		"permissions:\n  groups:\n    - name: operators\n      permissions:\n"+
			"        - \"/"+l3bpb.L3BService_ServiceDesc.ServiceName+"/*\"\n")

	t.Run("a verified certificate reaches the backend on all five calls", func(t *testing.T) {
		authentication := authConfig(t, auth.ModeEnabled, ca, identitiesPath, permissionsPath)
		clientCertificate := ca.IssueClient(t, login)

		backend := &recordingBackend{}
		address := healthGateway(t, ca, authentication, backend)
		client := dialHealth(t, address, ca, clientCertificate.Certificate)

		require.NoError(t, callHealth(ctx, client))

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
		authentication := authConfig(t, auth.ModeEnabled, ca, identitiesPath, permissionsPath)

		backend := &recordingBackend{}
		address := healthGateway(t, ca, authentication, backend)
		client := dialHealth(t, address, ca)

		// TLS alone does not grant an anonymous caller health authority.
		err := callHealth(ctx, client)
		require.Contains(t,
			[]codes.Code{codes.Unauthenticated, codes.PermissionDenied},
			status.Code(err), "%v", err,
		)
		require.Empty(t, backend.recorded())
	})

	t.Run("a certificate of another authority fails the handshake", func(t *testing.T) {
		authentication := authConfig(t, auth.ModeEnabled, ca, identitiesPath, permissionsPath)

		stranger := tlscert.NewCA(t)
		foreignCertificate := stranger.IssueClient(t, login)

		backend := &recordingBackend{}
		address := healthGateway(t, ca, authentication, backend)

		// Force the foreign chain to be sent rather than let the client omit
		// it. Pin TLS 1.2 so the refusal is observed during the handshake.
		dialer := tls.Dialer{Config: &tls.Config{
			RootCAs:    ca.Pool(),
			ServerName: "127.0.0.1",
			MinVersion: tls.VersionTLS12,
			MaxVersion: tls.VersionTLS12,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return &foreignCertificate.Certificate, nil
			},
		}}
		connection, handshakeErr := dialer.DialContext(ctx, "tcp", address)
		if connection != nil {
			t.Cleanup(func() { _ = connection.Close() })
		}
		require.ErrorContains(t, handshakeErr, "certificate")
		require.Empty(t, backend.recorded())
	})

	t.Run("a verified certificate of an unknown account is refused", func(t *testing.T) {
		// The provider knows another account, so this certificate verifies
		// and its name does not resolve.
		otherIdentities := writeFile(t, "identities.yaml",
			"identities:\n  - username: someone-else\n    groups: [operators]\n")
		authentication := authConfig(t, auth.ModeEnabled, ca, otherIdentities, permissionsPath)
		clientCertificate := ca.IssueClient(t, login)

		backend := &recordingBackend{}
		address := healthGateway(t, ca, authentication, backend)
		client := dialHealth(t, address, ca, clientCertificate.Certificate)

		err := callHealth(ctx, client)
		require.Equal(t, codes.Unauthenticated, status.Code(err), "%v", err)
		require.Empty(t, backend.recorded())
	})

	t.Run("a resolved account without the method permission is refused", func(t *testing.T) {
		// The account resolves, but the only granted method is another one.
		restricted := writeFile(t, "permissions.yaml",
			"permissions:\n  groups:\n    - name: operators\n      permissions:\n"+
				"        - \"/"+l3bpb.L3BService_ServiceDesc.ServiceName+"/GetHealthOutcome\"\n")
		authentication := authConfig(t, auth.ModeEnabled, ca, identitiesPath, restricted)
		clientCertificate := ca.IssueClient(t, login)

		backend := &recordingBackend{}
		address := healthGateway(t, ca, authentication, backend)
		client := dialHealth(t, address, ca, clientCertificate.Certificate)

		_, err := client.OpenHealthStream(ctx, &l3bpb.OpenHealthStreamRequest{
			AssignmentId: []byte("assignment"),
			ActivationId: []byte("activation"),
		})
		require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
		require.Empty(t, backend.recorded())

		// The negative must fail on the permission, not on a broken chain:
		// the method the record does allow still reaches the backend.
		_, err = client.GetHealthOutcome(ctx, &l3bpb.GetHealthOutcomeRequest{
			Context: healthContext(),
		})
		require.NoError(t, err)
		require.Len(t, backend.recorded(), 1)
		require.Equal(t, "GetHealthOutcome", backend.recorded()[0].method)
	})
}
