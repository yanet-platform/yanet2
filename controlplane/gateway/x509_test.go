package gateway_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// writeTestFile writes content under the test's temporary directory and
// returns the path.
func writeTestFile(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

// newX509AuthConfig builds an enabled auth config from YAML the way
// production parses it: identities know route-operator and alice, both in
// a group allowed every method, anonymous may only introspect and list
// services, the x509 authenticator trusts ca and a basic authenticator knows
// alice with the password "s3cret".
func newX509AuthConfig(t *testing.T, ca *tlscert.CA) auth.Config {
	t.Helper()

	hash, err := bcrypt.GenerateFromPassword([]byte("s3cret"), bcrypt.MinCost)
	require.NoError(t, err)

	identities := writeTestFile(t, "identities.yaml", "identities:\n"+
		"  - username: route-operator\n    groups: [operators]\n"+
		"  - username: alice\n    groups: [operators]\n")
	permissions := writeTestFile(t, "permissions.yaml", "permissions:\n"+
		"  groups:\n    - name: operators\n      permissions: [\"/*/*\"]\n"+
		"  users:\n    - username: anonymous\n      permissions:\n"+
		"        - \"/controlplane.ynfb.v1.AuthService/IntrospectToken\"\n"+
		"        - \"/controlplane.ynfb.v1.Gateway/ListServices\"\n")
	credentials := writeTestFile(t, "basic_auth.yaml", "credentials:\n"+
		"  - username: alice\n    password_hash: "+string(hash)+"\n")

	text := "mode: enabled\n" +
		"identity_providers:\n  - type: file\n    path: " + identities + "\n" +
		"permissions_path: " + permissions + "\n" +
		"authenticators:\n" +
		"  - type: basic\n    config:\n      credentials_path: " + credentials + "\n" +
		"  - type: x509\n    config:\n      ca_sources:\n        - " + ca.BundleFile() + "\n"

	var config auth.Config
	require.NoError(t, yaml.Unmarshal([]byte(text), &config))

	return config
}

// startX509Gateway runs a gateway serving TLS with a certificate issued by
// ca on a pre-bound listener, with any further options, and returns the
// address to dial.
func startX509Gateway(t *testing.T, ca *tlscert.CA, cfg gateway.Config, options ...gateway.GatewayOption) string {
	t.Helper()

	server := ca.IssueServer(t, "127.0.0.1")
	cfg.Server.TLS = &gateway.TLSConfig{
		KeyPairs: []xgrpc.KeyPairConfig{tlscert.FileKeyPair(t, server.CertFile, server.KeyFile)},
	}

	listener := NewTestListener(t)
	defaults := []gateway.GatewayOption{gateway.WithLog(zap.NewNop()), gateway.WithListener(listener)}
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

	return listener.Addr().String()
}

// dialAuth opens a TLS connection trusting ca, presenting the given client
// certificates if any, and returns an auth client over it.
func dialAuth(t *testing.T, address string, ca *tlscert.CA, certificates ...tls.Certificate) *ynfb.AuthServiceClient {
	t.Helper()

	creds := credentials.NewTLS(&tls.Config{
		RootCAs:      ca.Pool(),
		Certificates: certificates,
		MinVersion:   tls.VersionTLS12,
	})
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(creds))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return ynfb.NewAuthServiceClient(conn)
}

// introspectSelf asks the gateway who the caller is, with a bounded wait.
func introspectSelf(ctx context.Context, client *ynfb.AuthServiceClient) (*ynfb.PrincipalT, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	response, err := client.IntrospectToken(ctx, ynfb.NewIntrospectTokenRequest(""))
	if err != nil {
		return nil, err
	}

	principal := response.Principal(nil)
	if principal == nil {
		return nil, errors.New("introspection returned no principal")
	}
	return principal.UnPack(), nil
}

// Test_Gateway_X509_ClientCertificateBecomesPrincipal verifies that a call
// over a connection with a trusted client certificate and no token is
// authenticated as the certificate's common name, and that introspection
// with an empty token reports that identity.
func Test_Gateway_X509_ClientCertificateBecomesPrincipal(t *testing.T) {
	t.Parallel()

	ca := tlscert.NewCA(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	address := startX509Gateway(t, ca, cfg)

	client := dialAuth(t, address, ca, ca.IssueClient(t, "route-operator").Certificate)
	principal, err := introspectSelf(t.Context(), client)
	require.NoError(t, err)

	require.Equal(t, "route-operator", principal.User)
	require.Equal(t, []string{"operators"}, principal.Groups)
	require.Equal(t, "x509", principal.AuthMethod)
	require.False(t, principal.IsAnonymous)
}

// Test_Gateway_IdentityRefresh verifies that account revocation and recovery
// reach new RPCs on an existing authenticated client.
func Test_Gateway_IdentityRefresh(t *testing.T) {
	t.Parallel()
	ca := tlscert.NewCA(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	cfg.Auth.IdentityProviders[0].RefreshInterval = 5 * time.Millisecond
	path := cfg.Auth.IdentityProviders[0].Path
	initial, err := os.ReadFile(path)
	require.NoError(t, err)
	address := startX509Gateway(t, ca, cfg)
	client := dialAuth(t, address, ca, ca.IssueClient(t, "route-operator").Certificate)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.Eventually(t, func() bool {
		_, err := introspectSelf(ctx, client)
		return err == nil
	}, time.Second, 5*time.Millisecond)

	for _, tc := range []struct {
		content []byte
		code    codes.Code
	}{
		{[]byte("identities: [{username: route-operator, disabled: true}]\n"), codes.Unauthenticated},
		{initial, codes.OK},
		{[]byte("identities: []\n"), codes.Unauthenticated},
	} {
		next := path + ".next"
		require.NoError(t, os.WriteFile(next, tc.content, 0o600))
		require.NoError(t, os.Rename(next, path))
		require.Eventually(t, func() bool {
			_, err := introspectSelf(ctx, client)
			return status.Code(err) == tc.code
		}, time.Second, 5*time.Millisecond)
	}
}

// Test_Gateway_PermissionsRefresh verifies that grants and revocations reach
// new RPCs on the same authenticated client.
func Test_Gateway_PermissionsRefresh(t *testing.T) {
	t.Parallel()
	ca := tlscert.NewCA(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	cfg.Auth.PermissionsRefreshInterval = 5 * time.Millisecond
	path := cfg.Auth.PermissionsPath
	initial, err := os.ReadFile(path)
	require.NoError(t, err)
	address := startX509Gateway(t, ca, cfg)
	client := dialAuth(t, address, ca, ca.IssueClient(t, "route-operator").Certificate)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = introspectSelf(ctx, client)
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		content []byte
		code    codes.Code
	}{
		{name: "revoke group grant", content: []byte("permissions: {}\n"), code: codes.PermissionDenied},
		{name: "grant directly to user", content: []byte("permissions: {users: [{username: route-operator, permissions: ['/controlplane.ynfb.v1.AuthService/IntrospectToken']}]}\n"), code: codes.OK},
		{name: "revoke direct grant", content: []byte("permissions: {}\n"), code: codes.PermissionDenied},
		{name: "restore group grant", content: initial, code: codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := path + ".next"
			require.NoError(t, os.WriteFile(next, tc.content, 0o600))
			require.NoError(t, os.Rename(next, path))
			require.Eventually(t, func() bool {
				_, err := introspectSelf(ctx, client)
				return status.Code(err) == tc.code
			}, time.Second, 5*time.Millisecond)
		})
	}
}

// Test_Gateway_X509_NoCertificateIsAnonymous verifies that a TLS client
// without a certificate is still accepted by the listener and ends up
// anonymous, so the certificate stays optional at the transport.
func Test_Gateway_X509_NoCertificateIsAnonymous(t *testing.T) {
	t.Parallel()

	ca := tlscert.NewCA(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	address := startX509Gateway(t, ca, cfg)

	principal, err := introspectSelf(t.Context(), dialAuth(t, address, ca))
	require.NoError(t, err)

	require.True(t, principal.IsAnonymous)
	require.Equal(t, "none", principal.AuthMethod)
}

// Test_Gateway_X509_TokenWinsOverCertificate verifies that a token in the
// metadata identifies the call even when the connection carries a trusted
// certificate of someone else.
func Test_Gateway_X509_TokenWinsOverCertificate(t *testing.T) {
	t.Parallel()

	ca := tlscert.NewCA(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	address := startX509Gateway(t, ca, cfg)

	client := dialAuth(t, address, ca, ca.IssueClient(t, "route-operator").Certificate)
	token := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret"))
	ctx := metadata.AppendToOutgoingContext(t.Context(), "x-yanet-authentication", token)

	principal, err := introspectSelf(ctx, client)
	require.NoError(t, err)

	require.Equal(t, "alice", principal.User)
	require.Equal(t, "basic", principal.AuthMethod)
}

// Test_Gateway_X509_ExplicitTokenSelectsPrincipal verifies that an explicit
// token selects the subject even when the caller uses a client certificate.
func Test_Gateway_X509_ExplicitTokenSelectsPrincipal(t *testing.T) {
	t.Parallel()

	ca := tlscert.NewCA(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	address := startX509Gateway(t, ca, cfg)
	client := dialAuth(t, address, ca, ca.IssueClient(t, "route-operator").Certificate)

	token := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret"))
	started := time.Now().Unix()
	response, err := client.IntrospectToken(t.Context(), ynfb.NewIntrospectTokenRequest(token))
	require.NoError(t, err)
	principal := response.UnPack().Principal
	require.NotNil(t, principal)
	require.Equal(t, "alice", principal.User)
	require.Equal(t, []string{"operators"}, principal.Groups)
	require.Equal(t, "basic", principal.AuthMethod)
	require.False(t, principal.IsAnonymous)
	require.GreaterOrEqual(t, principal.AuthTime, started)
	require.LessOrEqual(t, principal.AuthTime, time.Now().Unix())
}

// Test_Gateway_X509_UnknownCommonNameIsRejected verifies that a trusted
// certificate whose common name no identity provider knows is refused
// rather than downgraded to anonymous.
func Test_Gateway_X509_UnknownCommonNameIsRejected(t *testing.T) {
	t.Parallel()

	ca := tlscert.NewCA(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	address := startX509Gateway(t, ca, cfg)

	client := dialAuth(t, address, ca, ca.IssueClient(t, "stranger").Certificate)
	_, err := introspectSelf(t.Context(), client)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
}

// Test_Gateway_X509_UntrustedCertificateFailsHandshake verifies that a
// client certificate from an authority outside the pool is rejected in the
// handshake, before any RPC is served.
func Test_Gateway_X509_UntrustedCertificateFailsHandshake(t *testing.T) {
	t.Parallel()

	ca := tlscert.NewCA(t)
	other := tlscert.NewCA(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	address := startX509Gateway(t, ca, cfg)

	client := dialAuth(t, address, ca, other.IssueClient(t, "route-operator").Certificate)
	_, err := introspectSelf(t.Context(), client)
	require.Equal(t, codes.Unavailable, status.Code(err))
}

// postUntilAnswered retries until the HTTP gateway responds and reads its body.
func postUntilAnswered(t *testing.T, client *http.Client, url, contentType string, payload []byte) (*http.Response, []byte) {
	t.Helper()

	var answer *http.Response
	var body []byte
	require.Eventually(t, func() bool {
		response, err := client.Post(url, contentType, bytes.NewReader(payload))
		if err != nil {
			return false
		}
		defer func() { _ = response.Body.Close() }()

		body, err = io.ReadAll(response.Body)
		answer = response
		return err == nil
	}, 5*time.Second, 50*time.Millisecond, "HTTP proxy did not answer")

	return answer, body
}

// Test_Gateway_HTTPS_RequestsClientCertificateOnlyForX509 verifies that the
// HTTPS listener asks for a client certificate only with an x509
// authenticator, and serves a client that presents none either way.
func Test_Gateway_HTTPS_RequestsClientCertificateOnlyForX509(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		x509 bool
	}{
		{name: "with an x509 authenticator", x509: true},
		{name: "without an x509 authenticator", x509: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ca := tlscert.NewCA(t)
			cfg := gateway.DefaultConfig()
			if tc.x509 {
				cfg.Auth = newX509AuthConfig(t, ca)
			}
			httpListener := NewTestListener(t)
			cfg.Server.HTTPEndpoint = httpListener.Addr().String()
			startX509Gateway(t, ca, cfg, gateway.WithHTTPListener(httpListener))

			var requested atomic.Bool
			client := &http.Client{
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{
						RootCAs:    ca.Pool(),
						MinVersion: tls.VersionTLS12,
						GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
							requested.Store(true)
							return &tls.Certificate{}, nil
						},
					},
				},
				Timeout: 5 * time.Second,
			}
			requireHTTPListServices(t, client, "https://"+cfg.Server.HTTPEndpoint)
			require.Equal(t, tc.x509, requested.Load(), "whether the HTTPS listener asked for a client certificate")
		})
	}
}

// Test_Gateway_HTTPS_ClientCertificateBecomesPrincipal verifies that an
// HTTP call is authenticated as the client certificate of its HTTPS
// connection over either HTTP version, and as anonymous without one.
func Test_Gateway_HTTPS_ClientCertificateBecomesPrincipal(t *testing.T) {
	t.Parallel()

	ca := tlscert.NewCA(t)
	server := ca.IssueServer(t, "127.0.0.1")
	client := ca.IssueClient(t, "route-operator")
	httpListener, httpsListener := NewTestListener(t), NewTestListener(t)
	httpAddress, httpsAddress := httpListener.Addr().String(), httpsListener.Addr().String()
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	cfg.Server.HTTP = &gateway.ListenerConfig{
		Endpoint: httpAddress,
		TLS:      newTLSListenerConfig(t, httpsAddress, server.CertFile, server.KeyFile),
	}
	runGateway(t, cfg,
		gateway.WithListener(NewTestListener(t)),
		gateway.WithHTTPListener(httpListener),
		gateway.WithHTTPSListener(httpsListener),
	)

	for _, tc := range []struct {
		name         string
		origin       string
		certificates []tls.Certificate
		http2        bool
		user         string
	}{
		{
			name:         "trusted certificate over https with http/2",
			origin:       "https://" + httpsAddress,
			certificates: []tls.Certificate{client.Certificate},
			http2:        true,
			user:         "route-operator",
		},
		{
			name:         "trusted certificate over https with http/1.1",
			origin:       "https://" + httpsAddress,
			certificates: []tls.Certificate{client.Certificate},
			user:         "route-operator",
		},
		{name: "no certificate over https", origin: "https://" + httpsAddress, http2: true, user: "anonymous"},
		{name: "plaintext http", origin: "http://" + httpAddress, user: "anonymous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpClient := &http.Client{
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{
						RootCAs:      ca.Pool(),
						Certificates: tc.certificates,
						MinVersion:   tls.VersionTLS12,
					},
					ForceAttemptHTTP2: tc.http2,
				},
				Timeout: 5 * time.Second,
			}
			url := tc.origin + "/api" + ynfb.AuthService_IntrospectToken_FullMethodName

			response, body := postUntilAnswered(t, httpClient, url, "application/flatbuffers", introspectionBody())
			require.Equal(t, http.StatusOK, response.StatusCode, string(body))
			require.Equal(t, tc.http2, response.ProtoMajor == 2, "whether the call went over HTTP/2")

			var introspection ynfb.IntrospectTokenResponse
			require.Equal(t, "application/flatbuffers", response.Header.Get("Content-Type"))
			require.True(t, introspection.InitFlatBuffer(body))
			principal := introspection.Principal(nil)
			require.NotNil(t, principal)
			require.Equal(t, tc.user, string(principal.User()))
		})
	}
}

// Test_Gateway_HTTPS_ConnectionsShareTheLoopback verifies that an HTTPS
// connection kept open after a call holds no in-process gRPC connection.
//
// That holds with or without a client certificate. Such a gRPC connection
// would cost about nine goroutines and 2 MiB of buffers for as long as the
// client keeps its HTTPS connection open, before any authentication when the
// client presents no certificate.
func Test_Gateway_HTTPS_ConnectionsShareTheLoopback(t *testing.T) {
	// Not parallel: it counts the goroutines of the whole process.
	const connections = 20

	ca := tlscert.NewCA(t)
	server := ca.IssueServer(t, "127.0.0.1")
	client := ca.IssueClient(t, "route-operator")
	httpsListener := NewTestListener(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	cfg.Server.HTTP = &gateway.ListenerConfig{
		TLS: newTLSListenerConfig(t, httpsListener.Addr().String(), server.CertFile, server.KeyFile),
	}
	runGateway(t, cfg, gateway.WithListener(NewTestListener(t)), gateway.WithHTTPSListener(httpsListener))

	url := "https://" + httpsListener.Addr().String() + "/api" + ynfb.AuthService_IntrospectToken_FullMethodName
	// Each client has a transport of its own, so each opens a connection of
	// its own and keeps it open until the test ends.
	newClient := func(certificates []tls.Certificate) *http.Client {
		transport := &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      ca.Pool(),
				Certificates: certificates,
				MinVersion:   tls.VersionTLS12,
			},
			ForceAttemptHTTP2: true,
		}
		t.Cleanup(transport.CloseIdleConnections)

		return &http.Client{Transport: transport, Timeout: 5 * time.Second}
	}

	// The first call opens the shared way into the loopback server.
	response, body := postUntilAnswered(t, newClient(nil), url, "application/flatbuffers", introspectionBody())
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))

	for _, tc := range []struct {
		name         string
		certificates []tls.Certificate
	}{
		{name: "without a client certificate"},
		{name: "with a client certificate", certificates: []tls.Certificate{client.Certificate}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := runtime.NumGoroutine()
			for range connections {
				response, err := newClient(tc.certificates).Post(url, "application/flatbuffers", bytes.NewReader(introspectionBody()))
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				require.Equal(t, http.StatusOK, response.StatusCode)
			}

			// An open HTTP/2 connection costs its client and the HTTP
			// server about three goroutines.
			//
			// A way of its own into the loopback server would cost about
			// nine more.
			require.Less(t, runtime.NumGoroutine()-before, connections*6,
				"goroutines added by the open HTTPS connections",
			)
		})
	}
}

// Test_NewGateway_X509RequiresServerTLS verifies that an x509 authenticator
// without server TLS is a startup error, since no handshake would ever
// verify a certificate for it.
func Test_NewGateway_X509RequiresServerTLS(t *testing.T) {
	t.Parallel()

	ca := tlscert.NewCA(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)

	_, err := gateway.NewGateway(cfg, gateway.WithLog(zap.NewNop()))
	require.ErrorContains(t, err, "x509 authenticator requires server.tls")
}

// Test_Gateway_X509_DedicatedTLS_VerifiesCertificatesOnlyOverTLS verifies
// that with a gRPC section serving plaintext and TLS side by side, a trusted
// client certificate identifies its caller over TLS, while a plaintext
// caller of the same gateway stays anonymous.
func Test_Gateway_X509_DedicatedTLS_VerifiesCertificatesOnlyOverTLS(t *testing.T) {
	t.Parallel()

	ca := tlscert.NewCA(t)
	cfg := gateway.DefaultConfig()
	cfg.Auth = newX509AuthConfig(t, ca)
	server := ca.IssueServer(t, "127.0.0.1")
	plaintextListener, tlsListener := startDedicatedTLSGateway(t, cfg, server.CertFile, server.KeyFile)
	plaintext := dialGateway(t, plaintextListener.Addr().String(), insecure.NewCredentials())
	tlsAddress := tlsListener.Addr().String()

	cases := []struct {
		name       string
		client     *ynfb.AuthServiceClient
		user       string
		authMethod string
		anonymous  bool
	}{
		{
			name:       "trusted certificate over TLS identifies its common name",
			client:     dialAuth(t, tlsAddress, ca, ca.IssueClient(t, "route-operator").Certificate),
			user:       "route-operator",
			authMethod: "x509",
		},
		{
			name:       "plaintext caller is anonymous",
			client:     ynfb.NewAuthServiceClient(plaintext),
			user:       "anonymous",
			authMethod: "none",
			anonymous:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			principal, err := introspectSelf(t.Context(), tc.client)
			require.NoError(t, err)

			require.Equal(t, tc.user, principal.User)
			require.Equal(t, tc.authMethod, principal.AuthMethod)
			require.Equal(t, tc.anonymous, principal.IsAnonymous)
		})
	}
}
