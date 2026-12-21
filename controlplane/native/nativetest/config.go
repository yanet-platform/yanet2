//go:build linux && (amd64 || arm64)

package nativetest

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// BindModule keeps the allocator mapping alive until the test stops its
// workers. Pass a borrowed service to the gateway so it cannot close it early.
func (m *Dataplane) BindModule(t testing.TB, module interface {
	NativeAgent() *agent.Agent
	Close() error
}) {
	t.Helper()
	t.Cleanup(func() { require.NoError(t, module.Close()) })
	unbind, err := m.BindAllocatorMapping(module.NativeAgent().Instance)
	require.NoError(t, err)
	t.Cleanup(unbind)
}

// BeforeSwitch observes the published generation while workers still run
// its predecessor. Preparation itself never invokes the observer.
func (m *Dataplane) BeforeSwitch(observe func(*layout.DpConfig, *layout.CpConfigGen)) cpconfig.Deliver {
	return func(dp *layout.DpConfig, gen *layout.CpConfigGen) error {
		if gen.Verdict.State == layout.CpConfigGenVerdictAccepted {
			observe(dp, gen)
		}
		return m.Deliver(dp, gen)
	}
}

// AttachAgent reserves the named agent's arena in the shared instance.
func (m *Dataplane) AttachAgent(t testing.TB, name string, memoryLimit uint64) *agent.Agent {
	t.Helper()
	owner, err := agent.Attach(m.Instance(), name, memoryLimit)
	require.NoError(t, err)
	return owner
}

// RetainConfig keeps a config handle until the test owning the mapping ends,
// even when a subtest publishes it. Superseded configs are freed; live ones
// remain in the arena until unmap. An abandoned mapping keeps its configs.
func (m *Dataplane) RetainConfig(free func() error) {
	m.atCleanup(func(t testing.TB) {
		if m.abandoned.Load() {
			return
		}
		if err := free(); err != nil && !errors.Is(err, cpconfig.ErrStillReferenced) {
			t.Errorf("release dataplane configuration: %v", err)
		}
	})
}

// UpdateFunction publishes the chains and delivers their generation to the workers.
func (m *Dataplane) UpdateFunction(config cpconfig.FunctionConfig) error {
	return cpconfig.UpdateFunctions(m.Instance(), []cpconfig.FunctionConfig{config}, cpconfig.WithDelivery(m.Deliver))
}

// UpdatePipeline publishes the function sequence and delivers its generation.
func (m *Dataplane) UpdatePipeline(config cpconfig.PipelineConfig) error {
	return cpconfig.UpdatePipelines(m.Instance(), []cpconfig.PipelineConfig{config}, cpconfig.WithDelivery(m.Deliver))
}

// WireChain publishes a single-chain function and its input pipeline.
func (m *Dataplane) WireChain(t testing.TB, pipeline, function string, modules []cpconfig.ChainModuleConfig) {
	t.Helper()
	require.NoError(t, m.UpdateFunction(cpconfig.FunctionConfig{
		Name: function,
		Chains: []cpconfig.FunctionChainConfig{{
			Chain:  cpconfig.ChainConfig{Name: function + "_chain", Modules: modules},
			Weight: 1,
		}},
	}))
	require.NoError(t, m.UpdatePipeline(cpconfig.PipelineConfig{Name: pipeline, Functions: []string{function}}))
}

// WireInput sends one device through the named input chain and an empty
// output pipeline. The caller owns the published device.
func (m *Dataplane) WireInput(t testing.TB, owner *agent.Agent, device, name string, modules []cpconfig.ChainModuleConfig) []*layout.CpDevice {
	t.Helper()
	require.NotEqual(t, "dummy", name, "input and output pipelines must differ")
	require.Same(t, m.Instance().Dp, owner.Instance.Dp)
	m.WireChain(t, name, name, modules)
	require.NoError(t, m.UpdatePipeline(cpconfig.PipelineConfig{Name: "dummy"}))
	return m.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name:   device,
		Input:  []cpconfig.DevicePipelineConfig{{Name: name, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
}

// UpdatePlainDevices publishes the owner's devices to this dataplane's workers.
func (m *Dataplane) UpdatePlainDevices(t testing.TB, owner *agent.Agent, devices ...cpconfig.DeviceConfig) []*layout.CpDevice {
	t.Helper()
	require.Same(t, m.Instance().Dp, owner.Instance.Dp)
	return UpdatePlainDevices(t, owner, m.Deliver, devices...)
}

// UpdatePlainDevices builds and publishes the devices in order.
//
// A failed build or publish frees what was built and fails the test.
func UpdatePlainDevices(t testing.TB, owner *agent.Agent, deliver cpconfig.Deliver, devices ...cpconfig.DeviceConfig) []*layout.CpDevice {
	t.Helper()
	built := make([]*layout.CpDevice, 0, len(devices))
	abandon := func(err error) {
		t.Helper()
		for _, device := range built {
			err = errors.Join(err, cpconfig.FreePlainDevice(device))
		}
		require.NoError(t, err)
	}
	for _, config := range devices {
		device, err := cpconfig.NewPlainDevice(owner, config)
		if err != nil {
			abandon(err)
		}
		built = append(built, device)
	}
	err := cpconfig.UpdateDevices(owner.Instance, built, cpconfig.WithDelivery(deliver))
	if err != nil {
		abandon(err)
	}
	return built
}
