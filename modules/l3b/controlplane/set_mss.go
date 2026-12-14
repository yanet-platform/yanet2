package l3b

import (
	"errors"
	"fmt"
	"sync/atomic"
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
func (m mssSettings) check(generation *zone.Generation) error {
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
	}
	return nil
}

// Without a publication, startup has no commit check to catch a concurrent takeover.
func checkStartupOwner(owner *agent.Agent) error {
	control := owner.Instance.Cp
	deadline := time.Now().Add(250 * time.Millisecond)
	for !atomic.CompareAndSwapUint32(&control.AgentLock.Locked, 0, 1) {
		if !time.Now().Before(deadline) {
			return syscall.EBUSY
		}
		time.Sleep(time.Millisecond)
	}
	defer shm.UnlockSpin(&control.AgentLock.Locked)
	if !agent.IsCurrent(control, owner.Agent) {
		return cpconfig.ErrSupersededOwner
	}
	return nil
}

func (m mssSettings) install(owner *agent.Agent, options []cpconfig.UpdateOption) (err error) {
	if len(m) == 0 {
		return checkStartupOwner(owner)
	}
	generation, err := pinOwner(owner, true)
	if err != nil {
		return err
	}
	defer cpconfig.DestroyReleased(owner.Agent)
	defer generation.Release()
	if err := m.check(generation); err != nil {
		return err
	}
	var candidates []*layout.CpModule
	defer func() {
		if err != nil {
			for _, module := range candidates {
				err = errors.Join(err, l3bshm.FreeSetMSS(module))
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
		return checkStartupOwner(owner)
	}
	check := cpconfig.WithGenerationCheck(func(old, _ *layout.CpConfigGen) error {
		if old != generation.Gen {
			return errors.New("generation changed during set_mss preparation")
		}
		return nil
	})
	options = append(options[:len(options):len(options)], check, cpconfig.WithCurrentWriter(owner.Agent))
	return cpconfig.UpdateModules(owner.Instance, candidates, options...)
}
