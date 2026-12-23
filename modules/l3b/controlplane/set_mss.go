package l3b

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"time"
	"unsafe"

	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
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

// A restart must not silently change a step already serving traffic.
func (m mssSettings) Check(generation *zone.Generation, options []cpconfig.UpdateOption) error {
	missing := len(m)
	for _, entry := range generation.Modules() {
		if entry.Type != "set_mss" {
			continue
		}
		limit, wanted := m[entry.Name]
		if entry.Agent != "l3b" && !wanted {
			continue
		}
		module := generation.LookupModule(entry.Type, entry.Name)
		if !wanted || entry.Agent != "l3b" || module == nil || (*layout.SetMssConfig)(unsafe.Pointer(module)).Limit != limit {
			return fmt.Errorf("set_mss %q conflicts with accepted configuration", entry.Name)
		}
		missing--
	}
	if missing > 0 && generation.Gen != nil {
		if dp := generation.Gen.DpConfig.Get(); dp != nil && dp.ExternalWorkerRounds && !cpconfig.HasDelivery(options) {
			return cpconfig.ErrNeedsDelivery
		}
	}
	return nil
}

// A writer can lose ownership while the workers acknowledge the publication.
func checkStartupOwner(owner *agent.Agent) error {
	control := owner.Instance.Cp
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if !owner.Instance.LockContext(ctx, &control.AgentLock.Locked) {
		if !owner.Instance.DataplaneAlive() {
			return zone.ErrNotReady
		}
		return syscall.EBUSY
	}
	defer shm.UnlockSpin(&control.AgentLock.Locked)
	if !agent.IsCurrent(control, owner) {
		return cpconfig.ErrSupersededOwner
	}
	return nil
}

func (m mssSettings) Install(owner *agent.Agent, options []cpconfig.UpdateOption) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	generation, err := pinOwner(ctx, owner, true)
	if err != nil {
		if !owner.Instance.DataplaneAlive() {
			return zone.ErrNotReady
		}
		if ctx.Err() != nil {
			return syscall.EBUSY
		}
		return err
	}
	defer cpconfig.DestroyReleasedIn(owner.Instance, owner.Agent)
	defer generation.Release()
	if err := m.Check(generation, options); err != nil {
		return err
	}
	var candidates []*layout.CpModule
	defer func() {
		if err != nil {
			for _, module := range candidates {
				err = errors.Join(err, l3bshm.FreeSetMSS(owner.Instance, module))
			}
		}
	}()
	for name, limit := range m {
		if generation.LookupModule("set_mss", name) != nil {
			continue
		}
		module, err := l3bshm.NewSetMSS(owner, name, limit)
		if err != nil {
			return err
		}
		candidates = append(candidates, module)
	}
	if len(candidates) == 0 {
		return nil
	}
	check := cpconfig.WithGenerationCheck(func(old, _ *layout.CpConfigGen) error {
		if old != generation.Gen {
			return errors.New("generation changed during set_mss preparation")
		}
		return nil
	})
	options = append(slices.Clip(options), check, cpconfig.WithCurrentWriter(owner))
	return cpconfig.UpdateModules(owner.Instance, candidates, options...)
}
