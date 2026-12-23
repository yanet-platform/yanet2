package acl

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// backend is the production Backend implementation backed by shared
// memory, which it builds, publishes and reads without cgo.
type backend struct {
	classifier aclshm.Classifier
	agent      *agent.Agent
	options    []cpconfig.UpdateOption
}

// NewBackend builds RFC tables in the shared memory of the agent.
//
// The update options reach every publication and delete; a dataplane
// whose workers take their contexts themselves needs none.
func NewBackend(owner *agent.Agent, options ...cpconfig.UpdateOption) *backend {
	return newBackend(owner, aclshm.ClassifierRFC, options...)
}

func newBackend(owner *agent.Agent, classifier aclshm.Classifier, options ...cpconfig.UpdateOption) *backend {
	return &backend{
		classifier: classifier,
		agent:      owner,
		options:    options,
	}
}

func (m *backend) NewModule(
	name string,
	rules []aclshm.ACLRule,
	fw4MapName, fw6MapName string,
) (ModuleHandle, error) {
	module, err := aclshm.NewConfig(m.agent, name, rules, fw4MapName, fw6MapName, aclshm.WithClassifier(m.classifier))
	if err != nil {
		return nil, fmt.Errorf("failed to create module config: %w", err)
	}

	return &moduleHandle{module: module}, nil
}

func (m *backend) UpdateModule(handle ModuleHandle) error {
	err := cpconfig.UpdateModules(m.agent.Instance, []*layout.CpModule{handle.Module()}, m.options...)
	if err != nil {
		return fmt.Errorf("failed to publish module config: %w", err)
	}
	return nil
}

func (m *backend) DeleteModule(name string) error {
	if err := cpconfig.DeleteModule(m.agent.Instance, moduleType, name, m.options...); err != nil {
		return fmt.Errorf("failed to delete module config type %q name %q: %w", moduleType, name, err)
	}
	return nil
}

func (m *backend) Pin() (*zone.Generation, error) {
	return m.agent.Instance.Pin()
}

// moduleHandle owns an ACL configuration the backend built until its free
// succeeds.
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
	if err := aclshm.FreeConfig(m.module); err != nil {
		return fmt.Errorf("failed to free module config: %w", err)
	}
	m.module = nil
	return nil
}

// Module returns the configuration's module header.
func (m *moduleHandle) Module() *layout.CpModule {
	return m.module
}

// GetInfo returns the compile time and the rule counts the configuration
// was built with.
func (m *moduleHandle) GetInfo() *aclshm.ConfigInfo {
	info := aclshm.Info(m.module)
	return &info
}
