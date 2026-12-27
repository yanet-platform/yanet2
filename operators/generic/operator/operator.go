// Package operator implements the generic operator: an instance pushes the
// module configs and functions its YAML config spells to every gateway.
package operator

import "github.com/yanet-platform/yanet2/common/go/operator"

// NewOperator builds an instance publishing module configs before functions.
//
// Files are loaded at construction and polled when an interval is configured.
func NewOperator(cfg *Config, options ...Option) (operator.Runnable, error) {
	opts := newOptions()
	for _, o := range options {
		o(opts)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	source, err := newFileSource(cfg, opts.Schemas)
	if err != nil {
		return nil, err
	}
	targets, err := source.Reload()
	if err != nil {
		return nil, err
	}
	staticOptions := []operator.StaticOption{operator.WithStaticLog(opts.Log)}
	if cfg.PollInterval > 0 {
		staticOptions = append(staticOptions, operator.WithStaticReload(cfg.PollInterval, source.Reload))
	}

	return operator.NewStaticModuleOperator(
		cfg.Name.Unwrap(),
		operator.StaticConfig{
			Server:    cfg.Server,
			Gateways:  cfg.Gateways,
			Register:  cfg.Register,
			Reconcile: cfg.Reconcile,
		},
		targets,
		staticOptions...,
	)
}
