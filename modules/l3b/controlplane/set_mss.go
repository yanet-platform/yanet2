package l3b

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
)

// MSSStep declares a named configuration; only an explicit chain uses it.
type MSSStep struct {
	Name  string  `yaml:"name"`
	Limit *uint16 `yaml:"limit"`
}

// UnmarshalYAML refuses implicit conversion of floating point values to integers.
func (m *MSSStep) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return errors.New("set_mss entry must be a mapping")
	}
	for idx := 0; idx < len(node.Content); idx += 2 {
		key, value := node.Content[idx].Value, node.Content[idx+1].ShortTag()
		if key == "name" && value == "!!str" || key == "limit" && (value == "!!int" || value == "!!null") {
			continue
		}
		return fmt.Errorf("invalid set_mss field %q", key)
	}
	type fields MSSStep
	return node.Decode((*fields)(m))
}

type mssSettings map[string]uint16

func mssLimits(steps []MSSStep) (mssSettings, error) {
	limits := make(mssSettings, len(steps))
	for _, step := range steps {
		if err := cpconfig.CheckModuleNames("set_mss", step.Name); err != nil {
			return nil, err
		}
		if _, ok := limits[step.Name]; ok || step.Name == "" {
			return nil, fmt.Errorf("empty or duplicate set_mss name %q", step.Name)
		}
		limits[step.Name] = 1220
		if step.Limit != nil {
			limits[step.Name] = *step.Limit
		}
	}
	return limits, nil
}

// A writer can lose ownership while the workers acknowledge the publication.
func checkStartupOwner(ctx context.Context, owner *agent.Agent) error {
	control := owner.Instance.Cp
	if !owner.Instance.LockContext(ctx, &control.AgentLock.Locked) {
		return errors.Join(syscall.EBUSY, ctx.Err())
	}
	defer shm.UnlockSpin(&control.AgentLock.Locked)
	if !agent.IsCurrent(control, owner.Agent) {
		return cpconfig.ErrSupersededOwner
	}
	return nil
}

const startupLockTimeout = 250 * time.Millisecond

func (m mssSettings) Install(owner *agent.Agent, options []cpconfig.UpdateOption) error {
	parent := cpconfig.LockContext(options)
	ctx, cancel := context.WithTimeout(parent, startupLockTimeout)
	defer cancel()
	if err := m.installSteps(ctx, owner, options); err != nil {
		return err
	}
	if len(m) != 0 {
		// The workers have committed the proposal; caller cancellation cannot undo it.
		parent = context.WithoutCancel(parent)
	}
	check, stop := context.WithTimeout(parent, startupLockTimeout)
	defer stop()
	return checkStartupOwner(check, owner)
}

func (m mssSettings) installSteps(ctx context.Context, owner *agent.Agent, options []cpconfig.UpdateOption) (err error) {
	generation, err := pinOwner(ctx, owner, true)
	if err != nil {
		if ctx.Err() != nil {
			return errors.Join(syscall.EBUSY, ctx.Err())
		}
		return err
	}
	defer cpconfig.DestroyReleasedContext(ctx, owner.Instance, owner.Agent)
	defer generation.ReleaseContext(ctx)
	if hasRetainedL3B(generation) {
		return errors.New("retained L3B state requires a cold start")
	}
	if len(m) == 0 {
		return nil
	}
	for name := range m {
		if generation.LookupModule("set_mss", name) != nil {
			return fmt.Errorf("set_mss %q conflicts with accepted configuration", name)
		}
	}
	if owner.Instance.Dp.ExternalWorkerRounds && !cpconfig.HasDelivery(options) {
		return cpconfig.ErrNeedsDelivery
	}
	var candidates []*layout.CpModule
	defer func() {
		if err != nil {
			for _, module := range candidates {
				l3bshm.DiscardSetMSS(module)
			}
		}
	}()
	for name, limit := range m {
		module, err := l3bshm.NewSetMSS(owner, name, limit)
		if err != nil {
			return err
		}
		candidates = append(candidates, module)
	}
	check := cpconfig.WithGenerationCheck(func(old, _ *layout.CpConfigGen) error {
		if old != generation.Gen {
			return errors.New("generation changed during set_mss preparation")
		}
		return nil
	})
	options = append(slices.Clip(options), check, cpconfig.WithLockTimeout(startupLockTimeout))
	return cpconfig.UpdateModules(owner.Instance, candidates, options...)
}
