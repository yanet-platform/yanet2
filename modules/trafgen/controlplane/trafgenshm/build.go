// Package trafgenshm builds shared-memory configurations for frame replay.
package trafgenshm

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/replay"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	trafgenfb "github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenfb/v1"
)

// NewConfig validates settings before allocating shared memory.
func NewConfig(owner *agent.Agent, name string, settings trafgenfb.SettingsT) (*layout.CpModule, error) {
	if err := cpconfig.CheckModuleNames("trafgen", name); err != nil {
		return nil, err
	}
	frames := replay.Frames{Data: settings.Data, Lengths: settings.Lengths}
	if err := replay.CheckFrames(frames); err != nil {
		return nil, fmt.Errorf("%w: %w", cpconfig.ErrInvalidInput, err)
	}
	context := &owner.Agent.MemoryContext
	config := shmalloc.AllocNode[layout.TrafgenModuleConfig](context, 0)
	if config == nil {
		return nil, shmalloc.ErrNoMemory
	}
	*config = layout.TrafgenModuleConfig{}
	if err := cpconfig.InitModule(&config.CpModule, owner, "trafgen", name); err != nil {
		shmalloc.FreeNode(context, config, 0)
		return nil, err
	}
	if err := replay.Init(&config.Replay, &config.CpModule.Entity.MemoryContext, owner.Instance.Dp.WorkerCount, frames, settings.RatePps); err != nil {
		destroy(config)
		return nil, err
	}
	return &config.CpModule, nil
}

// FreeConfig releases a configuration once no generation references it.
func FreeConfig(module *layout.CpModule) error {
	if err := cpconfig.TryDestroyModule(module); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	destroy((*layout.TrafgenModuleConfig)(unsafe.Pointer(module)))
	cpconfig.DestroyReleased(owner)
	return nil
}

func destroy(config *layout.TrafgenModuleConfig) {
	owner := config.CpModule.Entity.Agent.Get()
	replay.Free(&config.Replay, &config.CpModule.Entity.MemoryContext)
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.FreeNode(&owner.MemoryContext, config, 0)
}
