package bundle

import (
	"context"

	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth/core"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
)

// NewL3BIdentityResolver returns the identity resolver the l3b v2 health calls
// must be constructed with.
//
// The resolver reads the principal the gateway interceptor stored in the
// request context and reports it only when the admitting manager resolves
// credentials to accounts. When it does not, the resolver returns the zero
// identity: the v2 service refuses it with Unauthenticated and never reaches
// the backend, so an audit, disabled or provider-less gateway cannot submit
// health authority.
//
// Pass the same manager the interceptor chain uses, never a reconstructed
// pair of mode and provider: a mismatch would let an audit principal through
// as a resolved account, and no check inside the service could tell it apart.
//
// Only a direct builtin shares the server that admitted the request. The
// module proxy uses a separate connection and loses the original principal.
func NewL3BIdentityResolver(authority gateway.IdentityAuthority) l3b.IdentityResolver {
	return func(ctx context.Context) l3b.ResolvedIdentity {
		if authority == nil || !authority.ResolvesCredentials() {
			return l3b.ResolvedIdentity{}
		}
		principal := core.FromContext(ctx)
		if principal == nil {
			return l3b.ResolvedIdentity{}
		}
		return l3b.ResolvedIdentity{
			Username:   principal.User,
			AuthMethod: principal.AuthMethod,
			Anonymous:  principal.IsAnonymous,
		}
	}
}
