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

// AttachAgent reserves the named agent's arena in the shared instance.
func (m *Dataplane) AttachAgent(name string, memoryLimit uint64) *agent.Agent {
	m.t.Helper()
	owner, err := agent.Attach(m.Instance(), name, memoryLimit)
	require.NoError(m.t, err)
	return owner
}

// UpdateFunction publishes the chains and delivers their generation to the workers.
func (m *Dataplane) UpdateFunction(config cpconfig.FunctionConfig) error {
	return cpconfig.UpdateFunctions(m.Instance(), []cpconfig.FunctionConfig{config}, cpconfig.WithDelivery(m.Deliver))
}

// UpdatePipeline publishes the function sequence and delivers its generation.
func (m *Dataplane) UpdatePipeline(config cpconfig.PipelineConfig) error {
	return cpconfig.UpdatePipelines(m.Instance(), []cpconfig.PipelineConfig{config}, cpconfig.WithDelivery(m.Deliver))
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
