package trafgen

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	trafgenfb "github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenfb/v1"
	"github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenshm"
)

type backend struct {
	agent   *agent.Agent
	options []cpconfig.UpdateOption
}

// NewBackend publishes traffic generator configurations through the attached agent.
//
// The update options reach every publication and delete; a dataplane
// whose workers take their contexts themselves needs none.
func NewBackend(owner *agent.Agent, options ...cpconfig.UpdateOption) *backend {
	return &backend{
		agent:   owner,
		options: options,
	}
}

func (m *backend) Update(name string, settings trafgenfb.SettingsT) (crud.Handle, error) {
	module, err := trafgenshm.NewConfig(m.agent, name, settings)
	if err != nil {
		return nil, fmt.Errorf("failed to create module config: %w", err)
	}
	handle := &moduleHandle{module: module}

	err = cpconfig.UpdateModules(m.agent.Instance, []*layout.CpModule{module}, m.options...)
	if err != nil {
		err = fmt.Errorf("failed to publish module config: %w", err)
		if freeErr := handle.Free(); freeErr != nil {
			return nil, fmt.Errorf("%w; also failed to free the abandoned config: %w", err, freeErr)
		}
		return nil, err
	}

	return handle, nil
}

func (m *backend) Delete(name string) error {
	if err := cpconfig.DeleteModule(m.agent.Instance, moduleName, name, m.options...); err != nil {
		return fmt.Errorf("failed to delete module config type %q name %q: %w", moduleName, name, err)
	}
	return nil
}

// moduleHandle owns a trafgen configuration the backend built until its
// free succeeds.
type moduleHandle struct {
	module *layout.CpModule
}

// Free frees the configuration once no generation holds it.
//
// A refused free reports the configuration as still referenced and
// leaves the handle usable for a retry. Repeated calls after a success
// do nothing.
func (m *moduleHandle) Free() error {
	if m.module == nil {
		return nil
	}
	if err := trafgenshm.FreeConfig(m.module); err != nil {
		return fmt.Errorf("failed to free module config: %w", err)
	}
	m.module = nil
	return nil
}
