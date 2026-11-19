package nat64s

import (
	"github.com/c2h5oh/datasize"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	nat64spb "github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64spb/v1"
)

const (
	moduleType = "nat64s"
	agentName  = moduleType
)

// Option configures the NAT64sModule constructor.
type Option = modulebase.Option

// WithLog sets the logger for the nat64s module.
func WithLog(log *zap.Logger) Option {
	return modulebase.WithLog(log)
}

// NAT64sModule is the control-plane component of the stateful NAT64
// module.
type NAT64sModule struct {
	*modulebase.Base
}

func NewNAT64sModule(cfg *Config, options ...Option) (*NAT64sModule, error) {
	base, err := modulebase.NewBase(cfg.AttachConfig, agentName, cfg.Endpoint.Unwrap(), options...)
	if err != nil {
		return nil, err
	}

	// The session maps the configs link are the fwstate map service's
	// objects; this agent holds the module configs alone.
	backend := NewBackend(base.Agent(), NewMapRegistry(base.Agent()))
	service := NewNAT64sService(backend, WithServiceLog(base.Log()))
	base.AddService(nat64spb.NAT64SService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		nat64spb.RegisterNAT64SServiceServer(server, service)
	})

	return &NAT64sModule{
		Base: base,
	}, nil
}

// Config is the nat64s module configuration.
type Config struct {
	modulebase.BaseConfig `yaml:",inline"`
}

func DefaultConfig() *Config {
	return &Config{
		BaseConfig: modulebase.NewBaseConfig(16 * datasize.MB),
	}
}

// Default resets Config to DefaultConfig.
func (m *Config) Default() {
	*m = *DefaultConfig()
}
