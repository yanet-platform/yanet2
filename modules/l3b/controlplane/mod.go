// Package l3b implements the L3B module.
package l3b

import (
	"errors"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
)

// Option configures the L3BModule constructor.
type Option func(*moduleOptions)

type moduleOptions struct {
	Base          []modulebase.Option
	UpdateOptions []cpconfig.UpdateOption
	NewV2Backend  func(*agent.Agent, ...cpconfig.UpdateOption) BackendV2
	Identity      IdentityResolver
	Err           error
}

// WithLog sets the logger for the L3B module.
func WithLog(log *zap.Logger) Option {
	return func(o *moduleOptions) {
		o.Base = append(o.Base, modulebase.WithLog(log))
	}
}

// WithReadyDeadline bounds the wait for all dataplane instances to be ready.
func WithReadyDeadline(deadline time.Time) Option {
	return func(o *moduleOptions) {
		o.Base = append(o.Base, modulebase.WithReadyDeadline(deadline))
	}
}

// WithUpdateOptions configures publication to externally driven workers.
//
// A dataplane with workers of its own needs no delivery option.
func WithUpdateOptions(updates ...cpconfig.UpdateOption) Option {
	return func(o *moduleOptions) {
		o.UpdateOptions = updates
	}
}

// WithV2Backend constructs the sole v2 writer on the module's own attachment.
func WithV2Backend(factory func(*agent.Agent, ...cpconfig.UpdateOption) BackendV2, identity IdentityResolver) Option {
	return func(options *moduleOptions) {
		if factory == nil {
			options.Err = errors.New("l3b v2 requires a backend factory")
			return
		}
		options.NewV2Backend = factory
		options.Identity = identity
	}
}

// L3BModule exposes one generation of the L3B API.
type L3BModule struct{ *modulebase.Base }

func NewL3BModule(config *Config, options ...Option) (*L3BModule, error) {
	opts := &moduleOptions{}
	for _, option := range options {
		option(opts)
	}
	if opts.Err != nil {
		return nil, opts.Err
	}
	base, err := modulebase.NewNativeBase(config.AttachConfig, "l3b", config.Endpoint.Unwrap(), opts.Base...)
	if err != nil {
		return nil, err
	}
	if opts.NewV2Backend != nil {
		backend := opts.NewV2Backend(base.NativeAgent(), opts.UpdateOptions...)
		if backend == nil {
			return nil, errors.Join(errors.New("l3b v2 requires a backend"), base.Close())
		}
		service := NewServiceV2(backend, opts.Identity)
		base.AddService(service.ServicesNames()[0], service.RegisterService)
		return &L3BModule{Base: base}, nil
	}
	service := NewL3BService(NewBackend(base.NativeAgent(), opts.UpdateOptions...))
	base.AddService(l3bpb.L3BService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		l3bpb.RegisterL3BServiceServer(server, service)
	})
	return &L3BModule{Base: base}, nil
}
