// Package l3b implements L3b module.
package l3b

import (
	"errors"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/ffi"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
)

// Option configures the L3BModule constructor.
type Option func(*moduleOptions)

type moduleOptions struct {
	Log *zap.Logger
}

func newModuleOptions() *moduleOptions {
	return &moduleOptions{
		Log: zap.NewNop(),
	}
}

// WithLog sets the logger for the l3b module.
func WithLog(log *zap.Logger) Option {
	return func(o *moduleOptions) {
		o.Log = log
	}
}

// L3BModule is the control-plane component of the l3b module.
type L3BModule struct {
	cfg        *Config
	attachment *ffi.Attachment
	l3bService *L3BService
	publisher  *publisherRuntime
}

func NewL3BModule(cfg *Config, options ...Option) (*L3BModule, error) {
	if cfg.PublisherV2 != nil {
		return nil, errors.New("publisher_v2 requires a v2 backend; legacy attachment is not allowed")
	}
	opts := newModuleOptions()
	for _, o := range options {
		o(opts)
	}

	log := opts.Log.With(zap.String("module", "l3b"))

	attachment, err := ffi.Attach(cfg.AttachConfig, "l3b", log)
	if err != nil {
		return nil, err
	}

	return &L3BModule{
		cfg:        cfg,
		attachment: attachment,
		l3bService: NewL3BService(NewBackend(attachment.Agent)),
	}, nil
}

func (m *L3BModule) Name() string {
	return "l3b"
}

func (m *L3BModule) Endpoint() string {
	return m.cfg.Endpoint.Unwrap()
}

func (m *L3BModule) ServicesNames() []string {
	if m.l3bService == nil {
		return nil
	}
	return []string{l3bpb.L3BService_ServiceDesc.ServiceName}
}

func (m *L3BModule) RegisterService(server *grpc.Server) {
	if m.l3bService == nil {
		return
	}
	l3bpb.RegisterL3BServiceServer(server, m.l3bService)
}

// Close closes the module.
func (m *L3BModule) Close() error {
	if m.attachment == nil {
		return m.publisher.Close()
	}
	if m.publisher != nil {
		return errors.Join(m.publisher.Close(), m.attachment.Close())
	}
	return m.attachment.Close()
}
