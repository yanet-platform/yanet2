// Package l3b implements the L3B module.
package l3b

import (
	"errors"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
)

// Option configures the L3BModule constructor.
type Option func(*moduleOptions)

type moduleOptions struct {
	Base          []modulebase.Option
	UpdateOptions []cpconfig.UpdateOption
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

// L3BModule serves the unchanged v1 API through the native control plane.
type L3BModule struct {
	*modulebase.Base
	publisher *publisherRuntime
}

func NewL3BModule(config *Config, options ...Option) (*L3BModule, error) {
	if config.PublisherV2 != nil {
		return nil, errors.New("publisher_v2 requires a v2 backend; legacy attachment is not allowed")
	}
	opts := &moduleOptions{}
	for _, option := range options {
		option(opts)
	}
	base, err := modulebase.NewNativeBase(config.AttachConfig, "l3b", config.Endpoint.Unwrap(), opts.Base...)
	if err != nil {
		return nil, err
	}
	service := NewL3BService(NewBackend(base.NativeAgent(), opts.UpdateOptions...))
	base.AddService(l3bpb.L3BService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		l3bpb.RegisterL3BServiceServer(server, service)
	})
	return &L3BModule{Base: base}, nil
}

// Close closes the module.
func (m *L3BModule) Close() error {
	if m.publisher == nil {
		return m.Base.Close()
	}
	return errors.Join(m.publisher.Close(), m.Base.Close())
}
