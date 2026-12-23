package acl

import (
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/grpcmetrics"
	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
)

const moduleType = "acl"

// ModuleOption configures the ACLModule constructor.
type ModuleOption = modulebase.Option

// WithModuleLog sets the logger for the ACL module.
func WithModuleLog(log *zap.Logger) ModuleOption {
	return modulebase.WithLog(log)
}

// WithReadyDeadline bounds the ACL module's wait for the dataplane's
// instances when it attaches.
func WithReadyDeadline(deadline time.Time) ModuleOption {
	return modulebase.WithReadyDeadline(deadline)
}

// ACLModule is a control-plane component for ACL (Access Control List)
// module.
type ACLModule struct {
	*modulebase.Base

	aclService *ACLService
}

// NewACLModule creates a new ACL module instance.
func NewACLModule(cfg *Config, options ...ModuleOption) (*ACLModule, error) {
	if err := cfg.Classifier.Validate(); err != nil {
		return nil, err
	}
	base, err := modulebase.NewNativeBase(cfg.AttachConfig, moduleType, cfg.Endpoint.Unwrap(), options...)
	if err != nil {
		return nil, err
	}

	backend := NewBackend(base.NativeAgent())
	backend.Classifier = cfg.Classifier
	aclService := NewACLService(
		backend,
		WithLog(base.Log()),
		WithMetrics(grpcmetrics.NewFactory(
			grpcmetrics.WithLabeler(labeler),
		)),
	)
	metricsService := NewMetricsService(aclService)
	base.AddService(aclfb.ACLService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		aclfb.RegisterACLServiceServer(server, aclService)
	})
	base.AddService(aclfb.MetricsService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		aclfb.RegisterMetricsServiceServer(server, metricsService)
	})

	return &ACLModule{Base: base, aclService: aclService}, nil
}

// UnaryServerInterceptors returns the gRPC unary interceptors for this module.
func (m *ACLModule) UnaryServerInterceptors() []grpc.UnaryServerInterceptor {
	var interceptors []grpc.UnaryServerInterceptor
	if si := m.aclService.UnaryServerInterceptor(); si != nil {
		interceptors = append(interceptors, si)
	}
	return interceptors
}

func (m *ACLModule) Close() error {
	// In-flight metric collections read the shared memory outside the
	// drained request handlers; wait for them before releasing it.
	m.aclService.DrainMetricsReads()
	return m.Base.Close()
}
