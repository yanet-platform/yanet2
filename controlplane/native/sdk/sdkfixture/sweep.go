//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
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
func NewSweepConfig(owner *agent.Agent, name string, states []string) (*layout.CpModule, error) {
	if err := checkStates(states); err != nil {
		return nil, fmt.Errorf("states of module %q: %w", name, err)
	}
	build := func(config *moduleBlock[SweepConfig]) error {
		return buildSweep(config, states)
	}
	return newModule(owner, SweepType, name, build, destroySweep)
}

// FreeSweepConfig frees a sweep configuration no generation holds.
//
// One a generation holds is refused as still referenced, and nothing is
// freed.
func FreeSweepConfig(module *layout.CpModule) error {
	return freeModule(module, destroySweep)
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
func buildSweep(config *moduleBlock[SweepConfig], states []string) error {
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

// destroySweep frees the links the body holds, then the header and the
// block.
func destroySweep(config *moduleBlock[SweepConfig]) {
	freeSlice(&config.Header.Entity.MemoryContext, &config.Body.States)
	finiModule(config)
}
