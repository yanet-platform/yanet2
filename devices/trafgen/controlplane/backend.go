package trafgen

import (
	"fmt"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenshm"
)

// backend is the real Backend implementation backed by shared memory,
// which it builds and publishes without cgo.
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

func (m *backend) Update(name string, payload *DeviceState) (crud.Handle, error) {
	device, err := trafgenshm.NewDevice(m.agent, cpconfig.DeviceConfig{
		Name:   name,
		Input:  devicePipelines(payload.Input),
		Output: devicePipelines(payload.Output),
	}, flattenFrames(payload.Packets), payload.RatePps)
	if err != nil {
		return nil, fmt.Errorf("failed to create device config: %w", crud.NativeError(err, trafgenshm.ErrInvalidDevice))
	}
	handle := &deviceHandle{device: device}

	err = cpconfig.UpdateDevices(m.agent.Instance, []*layout.CpDevice{device}, m.options...)
	if err != nil {
		err = fmt.Errorf("failed to publish device config: %w", crud.NativeError(err))
		if freeErr := handle.Free(); freeErr != nil {
			return nil, fmt.Errorf("%w; also failed to free the abandoned config: %w", err, freeErr)
		}
		return nil, err
	}

	return handle, nil
}

func (m *backend) Delete(name string) error {
	if err := cpconfig.DeleteDevice(m.agent.Instance, name, m.options...); err != nil {
		return fmt.Errorf("failed to delete device %q: %w", name, crud.NativeError(err))
	}
	return nil
}

// flattenFrames concatenates the per-packet frames into the frames a
// device replays: their bytes back to back and the length of each.
func flattenFrames(packets [][]byte) trafgenshm.Frames {
	if len(packets) == 0 {
		return trafgenshm.Frames{}
	}

	lengths := make([]uint32, len(packets))
	total := 0
	for idx, packet := range packets {
		lengths[idx] = uint32(len(packet))
		total += len(packet)
	}

	data := make([]byte, 0, total)
	for _, packet := range packets {
		data = append(data, packet...)
	}

	return trafgenshm.Frames{Data: data, Lengths: lengths}
}

// devicePipelines converts service pipeline assignments into the pipelines
// a device entry runs.
func devicePipelines(pipelines []commonpb.Pipeline) []cpconfig.DevicePipelineConfig {
	out := make([]cpconfig.DevicePipelineConfig, 0, len(pipelines))
	for _, pipeline := range pipelines {
		out = append(out, cpconfig.DevicePipelineConfig{Name: pipeline.Name, Weight: pipeline.Weight})
	}
	return out
}

// deviceHandle owns a trafgen device the backend built until its free
// succeeds.
type deviceHandle struct {
	device *layout.CpDevice
}

// Free frees the device once no generation holds it.
//
// A refused free reports the device as still referenced and leaves the
// handle usable for a retry. Repeated calls after a success do nothing.
func (m *deviceHandle) Free() error {
	if m.device == nil {
		return nil
	}
	if err := trafgenshm.FreeDevice(m.device); err != nil {
		return fmt.Errorf("failed to free device config: %w", crud.NativeError(err))
	}
	m.device = nil
	return nil
}
