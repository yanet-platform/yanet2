package pdump

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/pdump/bindings/go/cbpf"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
)

// Settings are the capture parameters a module config is built from.
//
// Settings carry the name of the pre-existing ring object the module
// captures into. It is always set on a published config: a config update
// fills it in before the backend ever sees an empty value.
type Settings struct {
	Filter   string
	Mode     uint32
	Snaplen  uint32
	RingName string
	RatePPS  uint64
}

// backend is the production Backend implementation backed by shared memory,
// which it builds and publishes without cgo but for the filter compiler.
type backend struct {
	agent    *agent.Agent
	compiler *cbpf.Compiler
	options  []cpconfig.UpdateOption
}

// NewBackend creates a backend over the agent's shared memory that
// compiles filters with the compiler.
//
// The update options reach every publication and delete; a dataplane
// whose workers take their contexts themselves needs none.
func NewBackend(owner *agent.Agent, compiler *cbpf.Compiler, options ...cpconfig.UpdateOption) Backend {
	return &backend{
		agent:    owner,
		compiler: compiler,
		options:  options,
	}
}

// UpdateModule compiles the filter, builds a module config from the
// settings, links its ring by name and publishes it.
//
// The caller resolves and leases the ring before this call, so
// this only records the link; it does not check the ring exists or fits a
// record. A filter the compiler refuses and settings the build refuses
// report an invalid argument, an exhausted agent its exhaustion and a rate
// before any worker published the time the missing time. On error nothing
// stays allocated.
func (m *backend) UpdateModule(name string, settings Settings) (Module, error) {
	snaplen := settings.Snaplen
	if snaplen == 0 {
		snaplen = pdumpshm.DefaultSnaplen
	}
	program, err := m.compiler.Compile(settings.Filter, snaplen)
	if err != nil {
		return nil, fmt.Errorf("failed to compile the filter of %q: %w", name, crud.NativeError(err, cbpf.ErrInvalidFilter))
	}

	module, err := pdumpshm.NewConfig(m.agent, name, pdumpshm.Config{
		Filter:  settings.Filter,
		Program: program,
		Mode:    settings.Mode,
		Snaplen: settings.Snaplen,
		RatePPS: settings.RatePPS,
		Ring:    settings.RingName,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create %q module config: %w", name, crud.NativeError(err, pdumpshm.ErrInvalidConfig))
	}
	handle := &shmModule{module: module}

	if err := cpconfig.UpdateModules(m.agent.Instance, []*layout.CpModule{module}, m.options...); err != nil {
		err = fmt.Errorf("failed to publish module config: %w", crud.NativeError(err))
		if freeErr := handle.Free(); freeErr != nil {
			return nil, fmt.Errorf("%w; also failed to free the abandoned config: %w", err, freeErr)
		}
		return nil, err
	}

	return handle, nil
}

// DeleteModule removes the module config from the dataplane.
//
// It never touches the ring the config was linked to.
func (m *backend) DeleteModule(name string) error {
	if err := cpconfig.DeleteModule(m.agent.Instance, moduleType, name, m.options...); err != nil {
		return fmt.Errorf("failed to delete module config type %q name %q: %w", moduleType, name, crud.NativeError(err))
	}
	return nil
}

// shmModule owns a published module config until its free succeeds.
type shmModule struct {
	module *layout.CpModule
}

// Free frees the config once no generation holds it.
//
// A refused free reports the config as still referenced and leaves the
// handle usable for a retry. Repeated calls after a success do nothing.
func (m *shmModule) Free() error {
	if m.module == nil {
		return nil
	}
	if err := pdumpshm.FreeConfig(m.module); err != nil {
		return fmt.Errorf("failed to free module config: %w", crud.NativeError(err))
	}
	m.module = nil
	return nil
}
