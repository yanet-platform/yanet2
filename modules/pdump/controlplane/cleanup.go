package pdump

import (
	"errors"
	"fmt"
	"os"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// RetainedRing is a predecessor's ring the startup cleanup kept, with the
// refusal of its delete.
type RetainedRing struct {
	Name string
	Err  error
}

// staleTargets are the names of the pdump configurations and rings earlier
// agents of the name published, and the functions of the generation they
// were read from.
type staleTargets struct {
	Modules   []string
	Rings     []string
	Functions []zone.Function
}

// CleanupStale removes what earlier pdump agents published before any
// service admits RPCs: their captures leave every function chain, then
// their configurations and their rings are deleted.
//
// The previous control plane must have stopped and the startup must be the
// only writer of those names. A configuration or ring already gone is
// skipped, and a ring a module of another type still links is kept and
// returned. The owner must be its name's current agent. Completed removals
// are not rolled back on error. The update options reach every
// publication and delete.
func CleanupStale(owner *agent.Agent, options ...cpconfig.UpdateOption) ([]RetainedRing, error) {
	targets, err := findStaleTargets(owner)
	if err != nil {
		return nil, err
	}
	if len(targets.Modules) == 0 && len(targets.Rings) == 0 {
		return nil, nil
	}

	stale := map[string]struct{}{}
	for _, name := range targets.Modules {
		stale[name] = struct{}{}
	}
	instance := owner.Instance
	for _, function := range targets.Functions {
		filtered, changed := withoutStaleCaptures(function, stale)
		if !changed {
			continue
		}
		if err := cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{filtered}, options...); err != nil {
			return nil, fmt.Errorf("failed to update function %q: %w", function.Name, err)
		}
	}

	for _, name := range targets.Modules {
		err := cpconfig.DeleteModule(instance, moduleType, name, options...)
		if err != nil && !errors.Is(err, cpconfig.ErrNotFound) {
			return nil, fmt.Errorf("failed to delete stale pdump config %q: %w", name, err)
		}
	}

	var retained []RetainedRing
	for _, name := range targets.Rings {
		err := cpconfig.DeleteObject(instance, ringshm.ObjectType, name, options...)
		switch {
		case err == nil, errors.Is(err, cpconfig.ErrNotFound):
		case errors.Is(err, cpconfig.ErrObjectLinked):
			retained = append(retained, RetainedRing{Name: name, Err: err})
		default:
			return retained, fmt.Errorf("failed to delete stale ring %q: %w", name, err)
		}
	}
	return retained, nil
}

// findStaleTargets copies the names of the pdump configurations and rings
// a predecessor of the owner published, and the functions of that
// generation, as pdump_cleanup_targets_new does.
//
// It holds the configuration lock, so no update publishes meanwhile, and
// pins the published generation; the agent lock guards only the check that
// the owner is current and the walk of its predecessors.
func findStaleTargets(owner *agent.Agent) (staleTargets, error) {
	cp := owner.Instance.Cp
	lock := shm.LockPid(&cp.ConfigLock, int32(os.Getpid()))
	generation, err := owner.Instance.Pin()
	if err != nil {
		lock.Unlock()
		return staleTargets{}, err
	}
	// The release may take the agent lock, after the configuration lock
	// is gone, as C releases it.
	defer generation.Release()
	defer lock.Unlock()

	targets := staleTargets{Functions: generation.Functions()}
	shm.LockSpin(&cp.AgentLock.Locked)
	defer shm.UnlockSpin(&cp.AgentLock.Locked)
	if !agent.IsCurrent(cp, owner.Agent) {
		return staleTargets{}, fmt.Errorf("pdump cleanup requires the current agent: %w", cpconfig.ErrSupersededOwner)
	}
	for _, module := range generation.Modules() {
		if module.Type != moduleType {
			continue
		}
		published := generation.LookupModule(module.Type, module.Name)
		if ownedByPredecessor(owner.Agent, published.Entity.Agent.Get()) {
			targets.Modules = append(targets.Modules, module.Name)
		}
	}
	for _, object := range generation.Objects() {
		if object.Type != ringshm.ObjectType {
			continue
		}
		published := generation.LookupObject(object.Type, object.Name)
		if ownedByPredecessor(owner.Agent, published.Entity.Agent.Get()) {
			targets.Rings = append(targets.Rings, object.Name)
		}
	}
	return targets, nil
}

// ownedByPredecessor reports whether an entity's agent is one the owner's
// name had before the owner, as the agent chain links them.
//
// The caller holds the agent lock.
func ownedByPredecessor(owner, entityOwner *layout.Agent) bool {
	for previous := owner.Prev.Get(); previous != nil; previous = previous.Prev.Get() {
		if previous == entityOwner {
			return true
		}
	}
	return false
}

// withoutStaleCaptures returns the function with the stale pdump
// configurations left out of every chain, chain names, weights and module
// order kept, and whether any was left out.
func withoutStaleCaptures(function zone.Function, stale map[string]struct{}) (cpconfig.FunctionConfig, bool) {
	filtered := cpconfig.FunctionConfig{
		Name:   function.Name,
		Chains: make([]cpconfig.FunctionChainConfig, 0, len(function.Chains)),
	}
	changed := false
	for _, chain := range function.Chains {
		modules := make([]cpconfig.ChainModuleConfig, 0, len(chain.Modules))
		for _, module := range chain.Modules {
			_, remove := stale[module.Name]
			if module.Type == moduleType && remove {
				changed = true
				continue
			}
			modules = append(modules, cpconfig.ChainModuleConfig{Type: module.Type, Name: module.Name})
		}
		filtered.Chains = append(filtered.Chains, cpconfig.FunctionChainConfig{
			Chain:  cpconfig.ChainConfig{Name: chain.Name, Modules: modules},
			Weight: chain.Weight,
		})
	}
	return filtered, changed
}
