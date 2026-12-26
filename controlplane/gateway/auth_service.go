package gateway

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth/core"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// AuthService provides authentication introspection.
type AuthService struct {
	manager *auth.Manager
}

// NewAuthService creates a new AuthService.
func NewAuthService(manager *auth.Manager) *AuthService {
	return &AuthService{
		manager: manager,
	}
}

// IntrospectToken validates a token and returns principal information.
//
// An empty token introspects what the call itself presented: the token in
// its metadata or the client certificate of its connection.
func (m *AuthService) IntrospectToken(
	ctx context.Context,
	request *ynfb.IntrospectTokenRequest,
) (*xgrpc.FlatBuffer[ynfb.IntrospectTokenResponse], error) {
	credential := core.Credential{Token: string(request.Token())}
	if credential.Token == "" {
		credential = auth.ExtractCredential(ctx)
	}

	// IntrospectToken is not bound to a specific method, so we pass
	// an empty RequestInfo.
	requestInfo := &core.RequestInfo{}
	principal, err := m.manager.Authenticate(ctx, credential, requestInfo)
	if err != nil {
		return nil, status.Errorf(codes.Unauthenticated, "authentication failed: %v", err)
	}

	response := ynfb.IntrospectTokenResponseT{
		Principal: &ynfb.PrincipalT{
			User:        principal.User,
			Groups:      principal.Groups,
			AuthMethod:  principal.AuthMethod,
			AuthTime:    principal.AuthTime.Unix(),
			IsAnonymous: principal.IsAnonymous,
		},
	}
	builder := flatbuffers.NewBuilder(128)
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.IntrospectTokenResponse](builder), nil
}
