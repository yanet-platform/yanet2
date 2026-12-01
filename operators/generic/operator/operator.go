// Package operator implements the generic operator: an instance pushes the
// module configs and functions its YAML config spells to every gateway.
package operator

import (
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/yanet-platform/yanet2/common/go/operator"
)

// NewOperator builds an instance publishing module configs before functions.
//
// Only ordinary payloads are polled; cleanup inputs are frozen at construction.
// With shutdown enabled, runs are single-use and local close is idempotent;
// cancel and join the run before closing.
func NewOperator(cfg *Config, options ...Option) (operator.Runnable, error) {
	opts := newOptions()
	for _, o := range options {
		o(opts)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	source, err := newFileSource(cfg)
	if err != nil {
		return nil, err
	}
	targets, err := source.Reload()
	if err != nil {
		return nil, err
	}
	staticOptions := []operator.StaticOption{operator.WithStaticLog(opts.Log)}
	if cfg.Shutdown != nil {
		cleanup, err := prepareShutdown(cfg.Shutdown)
		if err != nil {
			return nil, err
		}
		staticOptions = append(staticOptions, operator.WithStaticCleanup(cleanup))
	}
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

// bindRequestName fills the request's config-naming field with the
// entry's name, refusing a file that names another config.
func bindRequestName(request proto.Message, config ModuleConfig) error {
	message := request.ProtoReflect()
	descriptor, ok := configNameField(message.Descriptor())
	if !ok {
		return nil
	}
	name := config.Name.Unwrap()
	switch got := message.Get(descriptor).String(); got {
	case "":
		message.Set(descriptor, protoreflect.ValueOfString(name))
	case name:
	default:
		return fmt.Errorf(
			"module config %q names config %q, but the entry is named %q",
			config.File.Unwrap(), got, name,
		)
	}
	return nil
}

// configNameField finds a supported top-level, singular string naming field,
// reporting absence when the request declares none.
func configNameField(descriptor protoreflect.MessageDescriptor) (protoreflect.FieldDescriptor, bool) {
	for _, field := range []protoreflect.Name{"name", "module_name", "config_name"} {
		found := descriptor.Fields().ByName(field)
		if found == nil || found.Kind() != protoreflect.StringKind ||
			found.IsList() || found.IsMap() {
			continue
		}
		return found, true
	}
	return nil, false
}

func prepareShutdown(config *ShutdownConfig) (operator.StaticCleanupConfig, error) {
	if err := config.Validate(); err != nil {
		return operator.StaticCleanupConfig{}, err
	}

	plan := operator.StaticCleanupConfig{Timeout: config.Timeout}
	for _, step := range config.Steps {
		var files *protoregistry.Files
		if step.Descriptors != "" {
			loaded, err := operator.LoadDescriptorSet(step.Descriptors)
			if err != nil {
				return plan, fmt.Errorf("shutdown step %q: %w", step.Name, err)
			}
			files = loaded
		}
		request, err := LoadRequest(step.Method, step.File, files)
		if err != nil {
			return plan, fmt.Errorf("shutdown step %q: %w", step.Name, err)
		}
		plan.Steps = append(plan.Steps, operator.StaticCleanupStep{
			Name: step.Name, Method: step.Method, Request: request,
			Descriptors: files, AllowNotFound: step.AllowNotFound,
		})
	}
	return plan, nil
}
