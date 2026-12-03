package bundle_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth/core"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// authority is a stand-in for the manager in the cases that only need a
// verdict, not a live authentication path.
type authority bool

func (m authority) ResolvesCredentials() bool { return bool(m) }

// withPrincipal returns a context carrying the given principal, as the
// authentication interceptor leaves it for the handler.
func withPrincipal(ctx context.Context, principal *core.Principal) context.Context {
	return core.WithPrincipal(ctx, principal)
}

// x509Principal is what a verified certificate yields when no account lookup
// runs: the subject and the method, with nothing to tell it from a resolved
// account.
func x509Principal() *core.Principal {
	return &core.Principal{
		User:       "l3b-operator",
		AuthMethod: "x509",
	}
}

// Test_NewL3BIdentityResolver_ResolvingAuthorityReportsPrincipal verifies that
// a manager which resolves accounts yields the principal it admitted.
func Test_NewL3BIdentityResolver_ResolvingAuthorityReportsPrincipal(t *testing.T) {
	resolver := bundle.NewL3BIdentityResolver(authority(true))

	identity := resolver(withPrincipal(t.Context(), x509Principal()))

	require.Equal(t, "l3b-operator", identity.Username)
	require.Equal(t, "x509", identity.AuthMethod)
	require.False(t, identity.Anonymous)
}

// Test_NewL3BIdentityResolver_AuditManagerKeepsNoAuthority verifies that a
// manager built from an audit configuration which does list an identity
// provider still resolves no account, and that the resolver refuses the
// principal audit mode produces.
//
// This is the case a pair of configuration flags gets wrong: the file names a
// provider, so "provider configured" is true, while the manager never
// consults it.
func Test_NewL3BIdentityResolver_AuditManagerKeepsNoAuthority(t *testing.T) {
	identitiesPath := filepath.Join(t.TempDir(), "identities.yaml")
	require.NoError(t, os.WriteFile(
		identitiesPath,
		[]byte("identities:\n  - username: l3b-operator\n"),
		0o600,
	))

	var config auth.Config
	require.NoError(t, yaml.Unmarshal([]byte(
		"mode: audit\n"+
			"identity_providers:\n"+
			"  - type: file\n"+
			"    path: "+identitiesPath+"\n",
	), &config))

	manager, err := auth.NewManager(&config)
	require.NoError(t, err)
	require.False(t, manager.ResolvesCredentials())

	resolver := bundle.NewL3BIdentityResolver(manager)

	require.Equal(
		t,
		l3b.ResolvedIdentity{},
		resolver(withPrincipal(t.Context(), x509Principal())),
	)
}

// Test_NewL3BIdentityResolver_NonResolvingAuthorityIsEmpty verifies that every
// manager which does not resolve accounts yields the zero identity even when
// the context carries an x509 principal, so the service refuses for the reason
// it names instead of admitting an unverified account.
func Test_NewL3BIdentityResolver_NonResolvingAuthorityIsEmpty(t *testing.T) {
	for _, principal := range []*core.Principal{
		nil,
		x509Principal(),
		{AuthMethod: "none", IsAnonymous: true},
	} {
		resolver := bundle.NewL3BIdentityResolver(authority(false))

		ctx := t.Context()
		if principal != nil {
			ctx = withPrincipal(ctx, principal)
		}

		require.Equal(t, l3b.ResolvedIdentity{}, resolver(ctx))
	}

	require.Equal(
		t,
		l3b.ResolvedIdentity{},
		bundle.NewL3BIdentityResolver(nil)(withPrincipal(t.Context(), x509Principal())),
	)
	// A typed nil manager must resolve nothing rather than panic.
	require.Equal(
		t,
		l3b.ResolvedIdentity{},
		bundle.NewL3BIdentityResolver((*auth.Manager)(nil))(
			withPrincipal(t.Context(), x509Principal()),
		),
	)
}

// healthBackend records the identity the service hands to a health call; any
// other call reaches the nil embedded interface and fails the test.
type healthBackend struct {
	l3b.BackendV2

	identity l3b.ResolvedIdentity
	called   bool
}

// OpenHealthStream records the resolved identity it receives.
func (m *healthBackend) OpenHealthStream(
	_ context.Context,
	identity l3b.ResolvedIdentity,
	_ *l3bpb.OpenHealthStreamRequest,
) (*l3bpb.OpenHealthStreamResponse, error) {
	m.called = true
	m.identity = identity

	return &l3bpb.OpenHealthStreamResponse{}, nil
}

// authConfig builds an authentication configuration the way the gateway parses
// it: a mode, a file identity provider, the RBAC store and one x509
// authenticator trusting ca.
//
// Audit mode ignores the provider entry, which is the point of the case below:
// the configuration names a provider the manager never consults.
func authConfig(
	t *testing.T,
	mode auth.Mode,
	ca *tlscert.CA,
	identitiesPath, permissionsPath string,
) auth.Config {
	t.Helper()

	text := "mode: " + string(mode) + "\n" +
		"identity_providers:\n" +
		"  - type: file\n" +
		"    path: " + identitiesPath + "\n" +
		"permissions_path: " + permissionsPath + "\n" +
		"authenticators:\n" +
		"  - type: x509\n" +
		"    config:\n" +
		"      ca_sources:\n" +
		"        - " + ca.BundleFile() + "\n"

	var config auth.Config
	require.NoError(t, yaml.Unmarshal([]byte(text), &config))

	return config
}

// verifiedCredential is the credential of a connection whose handshake
// verified keypair against ca.
func verifiedCredential(ca *tlscert.CA, keypair tlscert.Keypair) core.Credential {
	return core.Credential{
		TLS: &tls.ConnectionState{
			VerifiedChains: [][]*x509.Certificate{{keypair.Leaf, ca.Certificate()}},
		},
	}
}

// healthCall runs one health call through the production server interceptor:
// the manager admits the verified peer, the interceptor puts the principal on
// the context, and the service resolves it from there.
func healthCall(
	t *testing.T,
	manager *auth.Manager,
	service *l3b.ServiceV2,
	credential core.Credential,
) error {
	t.Helper()

	ctx := peer.NewContext(t.Context(), &peer.Peer{
		AuthInfo: credentials.TLSInfo{State: *credential.TLS},
	})
	request := &l3bpb.OpenHealthStreamRequest{
		AssignmentId: []byte("assignment"),
		ActivationId: []byte("activation"),
	}
	interceptor := auth.UnaryServerInterceptor(manager, zap.NewNop())

	_, err := interceptor(
		ctx,
		request,
		&grpc.UnaryServerInfo{
			FullMethod: "/" + l3bpb.L3BService_ServiceDesc.ServiceName + "/OpenHealthStream",
		},
		func(ctx context.Context, request any) (any, error) {
			return service.OpenHealthStream(ctx, request.(*l3bpb.OpenHealthStreamRequest))
		},
	)

	return err
}

// Test_ServiceV2_Health_IdentityComesFromTheManagerThatAdmitted verifies the
// whole chain through the production interceptor: the manager admits a
// verified certificate, installs the principal on the context, the resolver is
// built from that same manager, and the service either hands the account to
// the backend or refuses the call.
//
// The two managers differ only by mode. Both authenticate the same certificate
// into a principal carrying the same user and method, so the request cannot
// tell them apart; only the manager knows whether the account lookup ran.
func Test_ServiceV2_Health_IdentityComesFromTheManagerThatAdmitted(t *testing.T) {
	const login = "l3b-operator"

	ca := tlscert.NewCA(t)
	keypair := ca.IssueClient(t, login)
	credential := verifiedCredential(ca, keypair)

	identitiesPath := filepath.Join(t.TempDir(), "identities.yaml")
	require.NoError(t, os.WriteFile(
		identitiesPath,
		[]byte("identities:\n  - username: "+login+"\n    groups: [operators]\n"),
		0o600,
	))

	permissionsPath := filepath.Join(t.TempDir(), "permissions.yaml")
	require.NoError(t, os.WriteFile(
		permissionsPath,
		[]byte(
			"permissions:\n  groups:\n    - name: operators\n      permissions:\n"+
				"        - \"/"+l3bpb.L3BService_ServiceDesc.ServiceName+"/*\"\n",
		),
		0o600,
	))

	t.Run("enabled manager resolved the account and the call reaches the backend", func(t *testing.T) {
		config := authConfig(t, auth.ModeEnabled, ca, identitiesPath, permissionsPath)
		manager, err := auth.NewManager(&config)
		require.NoError(t, err)
		require.True(t, manager.ResolvesCredentials())

		backend := &healthBackend{}
		service := l3b.NewServiceV2(backend, bundle.NewL3BIdentityResolver(manager))

		require.NoError(t, healthCall(t, manager, service, credential))
		require.True(t, backend.called)
		require.Equal(t, login, backend.identity.Username)
		require.Equal(t, "x509", backend.identity.AuthMethod)
	})

	t.Run("audit manager admitted the same principal without resolving it", func(t *testing.T) {
		config := authConfig(t, auth.ModeAudit, ca, identitiesPath, permissionsPath)
		manager, err := auth.NewManager(&config)
		require.NoError(t, err)
		require.False(t, manager.ResolvesCredentials())

		backend := &healthBackend{}
		service := l3b.NewServiceV2(backend, bundle.NewL3BIdentityResolver(manager))

		err = healthCall(t, manager, service, credential)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		require.False(t, backend.called)
	})
}
