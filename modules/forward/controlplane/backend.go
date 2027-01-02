package forward

import (
	"fmt"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

type CounterView struct {
	Device   string
	Pipeline string
	Function string
	Chain    string
	Name     string
	Values   [][]uint64
}

// backend is the real Backend implementation backed by shared memory,
// which it builds, publishes and reads without cgo.
type backend struct {
	agent   *agent.Agent
	options []cpconfig.UpdateOption
}

// NewBackend creates a backend that operates on real shared memory
// through the agent.
//
// The update options reach every publication and delete; a dataplane
// whose workers take their contexts themselves needs none.
func NewBackend(owner *agent.Agent, options ...cpconfig.UpdateOption) *backend {
	return &backend{
		agent:   owner,
		options: options,
	}
}

func (m *backend) Update(name string, payload RuleSet) (crud.Handle, error) {
	module, err := forwardshm.NewConfig(m.agent, name, payload.Compiled)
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
	if err := cpconfig.DeleteModule(m.agent.Instance, moduleType, name, m.options...); err != nil {
		return fmt.Errorf("failed to delete module config type %q name %q: %w", moduleType, name, err)
	}
	return nil
}

// RuleCounters reads the counters at every position the published
// generation runs the configuration, for the rules it holds there.
func (m *backend) RuleCounters(name string, tags []metrics.Label) ([]CounterView, error) {
	return zone.ReadCurrent(m.agent.Instance.Pin, func(generation *zone.Generation) ([]CounterView, error) {
		module := generation.LookupModule(moduleType, name)
		if module == nil {
			return nil, nil
		}
		names, read := metrics.Query(tags, metrics.WithEntryCounters(forwardshm.RuleCounterNames(module)))
		if !read {
			return nil, nil
		}

		var views []CounterView
		for position := range generation.ModulePositions(moduleType) {
			if position.ModuleName != name {
				continue
			}

			counters, err := generation.ModuleCounters(position, names)
			if err != nil {
				return nil, err
			}
			for _, counter := range counters {
				views = append(views, CounterView{
					Device:   position.Device,
					Pipeline: position.Pipeline,
					Function: position.Function,
					Chain:    position.Chain,
					Name:     counter.Name,
					Values:   counter.Values,
				})
			}
		}
		return views, nil
	})
}

// moduleHandle owns a forward configuration the backend built until its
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
	if err := forwardshm.FreeConfig(m.module); err != nil {
		return fmt.Errorf("failed to free module config: %w", err)
	}
	m.module = nil
	return nil
}
