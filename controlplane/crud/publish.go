//go:build cgo

package crud

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/ffi"
)

// Module is a shared-memory module config under construction, ready to
// be published to the dataplane.
type Module interface {
	Free() error
	AsFFIModule() ffi.ModuleConfig
}

// PublishModule runs the build steps of a freshly created module config
// and publishes it to the dataplane.
//
// A nil build publishes the freshly created config as is. The abandoned
// config is freed when a build step or the publish fails, and a failed
// free is joined onto that step's own error.
func PublishModule[M Module](agent *ffi.Agent, module M, build func(module M) error) error {
	return PublishModuleThrough(
		module,
		build,
		func(module M) error {
			if err := agent.UpdateModules([]ffi.ModuleConfig{module.AsFFIModule()}); err != nil {
				return fmt.Errorf("failed to publish module config: %w", err)
			}
			return nil
		},
	)
}

// PublishModuleThrough runs the build steps of a freshly created module
// config and publishes it through the given step in place of the agent's
// module update: a module whose publication validates something of its
// own under the configuration lock publishes through that.
//
// The abandoned config is freed when a build step or the publish fails,
// and a failed free is joined onto that step's own error.
func PublishModuleThrough[M Module](module M, build, publish func(module M) error) error {
	if build != nil {
		if err := build(module); err != nil {
			return abandoned(module, err)
		}
	}

	if err := publish(module); err != nil {
		return abandoned(module, err)
	}

	return nil
}

// abandoned frees an abandoned module config, joining a failed free onto
// the step's error.
func abandoned(config interface{ Free() error }, err error) error {
	if freeErr := config.Free(); freeErr != nil {
		return fmt.Errorf("%w; also failed to free the abandoned config: %w", err, freeErr)
	}
	return err
}
