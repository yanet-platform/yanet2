package gateway

import (
	"context"
	"errors"
	"strings"

	flatbuffers "github.com/google/flatbuffers/go"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth/core"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

func backendKindToWire(k BackendKind) ynfb.BackendKind {
	switch k {
	case BackendKindBuiltin:
		return ynfb.BackendKindBACKEND_KIND_BUILTIN
	case BackendKindInProcess:
		return ynfb.BackendKindBACKEND_KIND_IN_PROCESS
	case BackendKindExternal:
		return ynfb.BackendKindBACKEND_KIND_EXTERNAL
	default:
		return ynfb.BackendKindBACKEND_KIND_UNSPECIFIED
	}
}

// A registration reply carries only its status. Each immutable message can
// be shared across concurrent calls.
var (
	registeredResponse = ynfb.NewRegisterResponse(ynfb.RegistrationStatusREGISTRATION_STATUS_REGISTERED)
	renewedResponse    = ynfb.NewRegisterResponse(ynfb.RegistrationStatusREGISTRATION_STATUS_RENEWED)
	updatedResponse    = ynfb.NewRegisterResponse(ynfb.RegistrationStatusREGISTRATION_STATUS_UPDATED)
)

// registerUnsafeEndpointPermission gates registration endpoint forms beyond
// a plain TCP host:port, such as a unix socket path.
//
// Dialing happens with the gateway's own privileges, so an endpoint outside
// the plain form is granted only to callers explicitly trusted with it.
const registerUnsafeEndpointPermission = ynfb.Gateway_Register_FullMethodName + "/UnsafeEndpoint"

// registerAuthorizer decides whether the caller of a registration may use a
// restricted endpoint form.
type registerAuthorizer interface {
	Authorize(ctx context.Context, principal *core.Principal, fullMethod string) error
}

// GatewayService is the gRPC service for the Gateway API.
type GatewayService struct {
	registry   *BackendRegistry
	authorizer registerAuthorizer
	log        *zap.Logger
}

// GatewayServiceOption configures the GatewayService constructor.
type GatewayServiceOption func(*gatewayServiceOptions)

type gatewayServiceOptions struct {
	Authorizer registerAuthorizer
	Log        *zap.Logger
}

func newGatewayServiceOptions() *gatewayServiceOptions {
	return &gatewayServiceOptions{
		Log: zap.NewNop(),
	}
}

// WithGatewayServiceLog sets the logger for the gateway service.
func WithGatewayServiceLog(log *zap.Logger) GatewayServiceOption {
	return func(o *gatewayServiceOptions) {
		o.Log = log
	}
}

// WithGatewayServiceAuthorizer sets the authorizer gating restricted
// registration endpoint forms.
//
// A service without one keeps every endpoint form open to every caller.
func WithGatewayServiceAuthorizer(authorizer registerAuthorizer) GatewayServiceOption {
	return func(o *gatewayServiceOptions) {
		o.Authorizer = authorizer
	}
}

// NewGatewayService creates a new GatewayService.
func NewGatewayService(registry *BackendRegistry, options ...GatewayServiceOption) *GatewayService {
	opts := newGatewayServiceOptions()
	for _, o := range options {
		o(opts)
	}

	return &GatewayService{
		registry:   registry,
		authorizer: opts.Authorizer,
		log:        opts.Log,
	}
}

// ListServices returns all currently registered backends.
func (m *GatewayService) ListServices(
	ctx context.Context,
	req *ynfb.ListServicesRequest,
) (*xgrpc.FlatBuffer[ynfb.ListServicesResponse], error) {
	backends := m.registry.ListBackends()
	builder := flatbuffers.NewBuilder(128 * len(backends))
	offsets := make([]flatbuffers.UOffsetT, len(backends))
	for idx, backend := range backends {
		lastSeen := backend.LastSeenAt()
		entry := ynfb.RegisteredBackendT{
			Backend: &ynfb.BackendDescT{
				Name:     backend.Service(),
				Endpoint: backend.Endpoint(),
			},
			LastSeenAt: &ynfb.TimestampT{Seconds: lastSeen.Unix(), Nanos: int32(lastSeen.Nanosecond())},
			Kind:       backendKindToWire(backend.Kind()),
		}
		offsets[idx] = entry.Pack(builder)
	}
	services := builder.CreateVectorOfTables(offsets)
	ynfb.ListServicesResponseStart(builder)
	ynfb.ListServicesResponseAddServices(builder, services)
	builder.Finish(ynfb.ListServicesResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ynfb.ListServicesResponse](builder), nil
}

// Register registers a new module in the Gateway API.
func (m *GatewayService) Register(
	ctx context.Context,
	req *ynfb.RegisterRequest,
) (*xgrpc.FlatBuffer[ynfb.RegisterResponse], error) {
	backend := req.Backend(nil)
	name := string(backend.Name())
	endpoint := string(backend.Endpoint())

	// Every registrant that reaches this RPC runs outside the gateway
	// process: in-process services register directly and never call it.
	kind := BackendKindExternal

	log := m.log.With(
		zap.String("service", name),
		zap.String("endpoint", endpoint),
		zap.Stringer("kind", kind),
	)
	log.Debug("registering service in registry")

	// A unix endpoint is dialed with the gateway's own privileges, so it
	// needs an explicit grant. A gateway without an authorizer runs open.
	if strings.HasPrefix(endpoint, "/") && m.authorizer != nil {
		if authErr := m.authorizer.Authorize(ctx, core.FromContext(ctx), registerUnsafeEndpointPermission); authErr != nil {
			log.Warn("denied unsafe registration endpoint", zap.Error(authErr))
			return nil, status.Errorf(
				codes.PermissionDenied,
				"endpoint %q requires the %s permission",
				endpoint,
				registerUnsafeEndpointPermission,
			)
		}
	}

	// Fast path: skip dialing when the endpoint is unchanged.
	//
	// A registration that races in between this check and RegisterBackend
	// below is resolved there authoritatively (the redundant connection is
	// closed), so this check need not be the linearization point.
	if m.registry.Renew(name, endpoint) {
		log.Debug("renewed service registration in registry")
		return renewedResponse, nil
	}

	b, err := dialBackend(endpoint, insecure.NewCredentials())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	regStatus, err := m.registry.RegisterBackend(name, b, kind)
	if err != nil {
		// The registry never took ownership of the backend.
		_ = b.Close()
		if errors.Is(err, ErrBackendKindMismatch) {
			log.Warn("rejected service registration over an in-process registration")
			return nil, status.Errorf(
				codes.PermissionDenied,
				"service name %q is not available for external registration",
				name,
			)
		}
		return nil, status.Error(codes.Internal, err.Error())
	}
	switch regStatus {
	case RegistrationRegistered:
		log.Info("registered service in registry")
		return registeredResponse, nil
	case RegistrationUpdated:
		log.Info("updated service endpoint in registry")
		return updatedResponse, nil
	default:
		log.Debug("renewed service registration in registry")
		return renewedResponse, nil
	}
}
