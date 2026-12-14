//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
)

// NewSweepConfig builds a sweep configuration named name in the agent's
// memory: a link to each state object named in states, in their order,
// which a generation must hold when the configuration is published, and
// the counters picked and swept.
//
// A name its field cannot hold, the states' included, and a state named
// twice, whose commit would panic in the dataplane and abort it, are
// refused before anything is allocated. A failure frees what the build
// took; an exhausted agent fails with the allocator's out-of-memory error.
func NewSweepConfig(owner *agent.Agent, name string, states []string) (*SweepHandle, error) {
	if err := checkStates(states); err != nil {
		return nil, fmt.Errorf("states of module %q: %w", name, err)
	}
	return sdk.BuildModule(owner, name, func(config *SweepModule) error {
		return buildSweep(config, states)
	})
}

// checkStates refuses a state name its field cannot hold and a state
// named twice.
func checkStates(states []string) error {
	positions := map[string]int{}
	for idx, state := range states {
		if err := cpconfig.CheckObjectNames(StateType, state); err != nil {
			return fmt.Errorf("state %d: %w", idx, err)
		}
		if first, ok := positions[state]; ok {
			return fmt.Errorf("states %d and %d: %q named twice: %w", first, idx, state, ErrInvalidArgument)
		}
		positions[state] = idx
	}
	return nil
}

// buildSweep builds the body in its order: the links, then the counters.
func buildSweep(config *SweepModule, states []string) error {
	module := &config.Header
	body := &config.Body
	indexes, err := cpconfig.LinkObjects(module, StateType, states)
	if err != nil {
		return fmt.Errorf("states: %w", err)
	}
	links, err := newSlice(&module.Entity.MemoryContext, &body.States, uint64(len(states)))
	if err != nil {
		return fmt.Errorf("states: %w", err)
	}
	for idx, index := range indexes {
		links[idx].Index = index
	}
	if body.Picked.Id, err = cpconfig.RegisterCounter(&module.CounterRegistry, "picked", countValues); err != nil {
		return fmt.Errorf("counter picked: %w", err)
	}
	if body.Swept.Id, err = cpconfig.RegisterCounter(&module.CounterRegistry, "swept", countValues); err != nil {
		return fmt.Errorf("counter swept: %w", err)
	}
	return nil
}

// ReleaseResources frees the array of links, not the objects they name.
func (m *SweepModule) ReleaseResources() {
	freeSlice(&m.Header.Entity.MemoryContext, &m.Body.States)
}
