package vlan

import (
	"fmt"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	plain "github.com/yanet-platform/yanet2/devices/plain/controlplane"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
)

// TestUpdateDevice_DrainsUnusedDevices verifies that repeated UpdateDevice
// calls do not leak shared-memory arena space.
//
// Each update after the first supersedes the previous generation's device;
// freeing that handle destroys it once it is dangling, so the arena must
// settle after the first supersede instead of decreasing indefinitely.
func TestUpdateDevice_DrainsUnusedDevices(t *testing.T) {
	dataplane := newDataplane(t, nil, "vlan")
	owner := attachAgent(t, dataplane, "vlan")

	service := NewDeviceVlanService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	request := &vlanpb.UpdateDeviceVlanRequest{
		Name:   "d0",
		Device: &commonpb.Device{},
		Vlan:   100,
	}

	const updateCount = 32

	var previousFreeBytes uintptr
	for idx := range updateCount {
		_, err := service.UpdateDevice(t.Context(), request)
		require.NoError(t, err)

		freeBytes := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
		// The first supersede is measured before anything was freed
		// against it; every later update destroys its superseded
		// predecessor, so free bytes must hold steady from there on.
		if idx > 1 {
			require.Equalf(
				t,
				previousFreeBytes,
				freeBytes,
				"free bytes changed on update %d: %d -> %d",
				idx,
				previousFreeBytes,
				freeBytes,
			)
		}
		previousFreeBytes = freeBytes
	}
}

// Test_DeviceVlanService_ShowDevice_UnknownName verifies that ShowDevice
// reports NotFound for a name absent from the dataplane device registry.
func Test_DeviceVlanService_ShowDevice_UnknownName(t *testing.T) {
	dataplane := newDataplane(t, nil, "vlan")
	owner := attachAgent(t, dataplane, "vlan")

	service := NewDeviceVlanService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))

	resp, err := service.ShowDevice(t.Context(), &vlanpb.ShowDeviceVlanRequest{Name: "absent"})

	require.Nil(t, resp)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_DeviceVlanService_ShowDevice_ReportsVlanAndBindings verifies that
// ShowDevice follows the latest published generation.
//
// The device is republished with a different vlan id and binding set
// between two reads, so the second read must report the replacement.
func Test_DeviceVlanService_ShowDevice_ReportsVlanAndBindings(t *testing.T) {
	dataplane := newDataplane(t, nil, "vlan")
	owner := attachAgent(t, dataplane, "vlan")

	require.NoError(t, cpconfig.UpdatePipelines(
		dataplane.Instance(),
		[]cpconfig.PipelineConfig{{Name: "p-in"}, {Name: "p-out"}},
		cpconfig.WithDelivery(dataplane.Deliver),
	))

	service := NewDeviceVlanService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))

	_, err := service.UpdateDevice(t.Context(), &vlanpb.UpdateDeviceVlanRequest{
		Name: "d0",
		Device: &commonpb.Device{
			Input:  []*commonpb.DevicePipeline{{Name: "p-in", Weight: 3}},
			Output: []*commonpb.DevicePipeline{{Name: "p-out", Weight: 1}},
		},
		Vlan: 100,
	})
	require.NoError(t, err)

	resp, err := service.ShowDevice(t.Context(), &vlanpb.ShowDeviceVlanRequest{Name: "d0"})
	require.NoError(t, err)
	require.Equal(t, uint32(100), resp.GetVlan())
	require.True(t, proto.Equal(&commonpb.Device{
		Input:  []*commonpb.DevicePipeline{{Name: "p-in", Weight: 3}},
		Output: []*commonpb.DevicePipeline{{Name: "p-out", Weight: 1}},
	}, resp.GetDevice()))

	_, err = service.UpdateDevice(t.Context(), &vlanpb.UpdateDeviceVlanRequest{
		Name: "d0",
		Device: &commonpb.Device{
			Output: []*commonpb.DevicePipeline{{Name: "p-out", Weight: 5}},
		},
		Vlan: 200,
	})
	require.NoError(t, err)

	resp, err = service.ShowDevice(t.Context(), &vlanpb.ShowDeviceVlanRequest{Name: "d0"})
	require.NoError(t, err)
	require.Equal(t, uint32(200), resp.GetVlan())
	require.True(t, proto.Equal(&commonpb.Device{
		Output: []*commonpb.DevicePipeline{{Name: "p-out", Weight: 5}},
	}, resp.GetDevice()))
}

// Test_DeviceVlanService_ShowDevice_IgnoresOtherDeviceTypes verifies that
// ShowDevice reports NotFound for a name registered by a device of a
// different type, exercising the registry type filter.
func Test_DeviceVlanService_ShowDevice_IgnoresOtherDeviceTypes(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain", "vlan")

	plainAgent := attachAgent(t, dataplane, "plain")

	port := plain.NewDevicePlainService(plain.NewBackend(plainAgent, cpconfig.WithDelivery(dataplane.Deliver)))
	_, err := port.UpdateDevice(t.Context(), fbtest.Receive(plainfb.NewUpdateDevicePlainRequest("p0", nil)))
	require.NoError(t, err)

	vlanAgent := attachAgent(t, dataplane, "vlan")

	service := NewDeviceVlanService(NewBackend(vlanAgent, cpconfig.WithDelivery(dataplane.Deliver)))

	resp, err := service.ShowDevice(t.Context(), &vlanpb.ShowDeviceVlanRequest{Name: "p0"})

	require.Nil(t, resp)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// newDataplane starts a one-worker dataplane with the topology devices
// that loads the device types.
func newDataplane(t *testing.T, devices []string, deviceTypes ...string) *nativetest.Dataplane {
	t.Helper()
	return nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(datasize.MB * 32),
		Devices:     devices,
		DeviceTypes: deviceTypes,
	})
}

// attachAgent attaches a 2 MB agent of the name to the dataplane.
func attachAgent(t *testing.T, dataplane *nativetest.Dataplane, name string) *agent.Agent {
	t.Helper()
	owner, err := agent.Attach(dataplane.Instance(), name, uint64(datasize.MB*2))
	require.NoError(t, err)
	return owner
}

// TestDeleteDevice_ReleasesPublishedDevice verifies that deleting a
// device removes it from the dataplane registry and forgets the published
// entry, so the handle is reclaimed rather than left for a later update
// under the same name.
func TestDeleteDevice_ReleasesPublishedDevice(t *testing.T) {
	dataplane := newDataplane(t, nil, "vlan")
	owner := attachAgent(t, dataplane, "vlan")

	service := NewDeviceVlanService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	_, err := service.UpdateDevice(t.Context(), &vlanpb.UpdateDeviceVlanRequest{
		Name:   "v0",
		Device: &commonpb.Device{},
		Vlan:   100,
	})
	require.NoError(t, err)
	_, err = service.ShowDevice(t.Context(), &vlanpb.ShowDeviceVlanRequest{Name: "v0"})
	require.NoError(t, err)

	require.NoError(t, service.DeleteDevice("v0"))

	_, err = service.ShowDevice(t.Context(), &vlanpb.ShowDeviceVlanRequest{Name: "v0"})
	require.Equal(t, codes.NotFound, status.Code(err))
	err = service.DeleteDevice("v0")
	require.ErrorIs(t, err, configstore.ErrNotFound)
}

// TestDeleteDevice_MissingDevice verifies that deleting a name neither the
// service nor the dataplane holds reports not found.
func TestDeleteDevice_MissingDevice(t *testing.T) {
	dataplane := newDataplane(t, nil, "vlan")
	owner := attachAgent(t, dataplane, "vlan")

	service := NewDeviceVlanService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))

	err := service.DeleteDevice("absent")

	require.ErrorIs(t, err, configstore.ErrNotFound)
}

// Test_DeviceVlanService_UpdateDevice_ReportsRefusalStatuses verifies
// that an update the real backend refuses reports the status of the
// refusal's kind and publishes nothing.
//
// An over-long name and a weight past the bound report an invalid
// argument, a pipeline no generation holds a failed precondition and
// exhausted agent memory exhausted resources.
func Test_DeviceVlanService_UpdateDevice_ReportsRefusalStatuses(t *testing.T) {
	many := make([]*commonpb.DevicePipeline, 4096)
	for idx := range many {
		many[idx] = &commonpb.DevicePipeline{Name: fmt.Sprintf("pipeline-%d", idx), Weight: 1}
	}

	cases := []struct {
		name        string
		agentMemory datasize.ByteSize
		device      string
		pipelines   []*commonpb.DevicePipeline
		code        codes.Code
	}{
		{
			name:        "over-long name",
			agentMemory: 2 * datasize.MB,
			device:      strings.Repeat("d", 128),
			code:        codes.InvalidArgument,
		},
		{
			name:        "weight past the bound",
			agentMemory: 2 * datasize.MB,
			device:      "d0",
			pipelines:   []*commonpb.DevicePipeline{{Name: "p0", Weight: 65536}},
			code:        codes.InvalidArgument,
		},
		{
			name:        "missing pipeline",
			agentMemory: 2 * datasize.MB,
			device:      "d0",
			pipelines:   []*commonpb.DevicePipeline{{Name: "absent", Weight: 1}},
			code:        codes.FailedPrecondition,
		},
		{
			name:        "agent memory exhausted",
			agentMemory: 64 * datasize.KB,
			device:      "d0",
			pipelines:   many,
			code:        codes.ResourceExhausted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane := newDataplane(t, nil, "vlan")
			owner, err := agent.Attach(dataplane.Instance(), "vlan", uint64(tc.agentMemory))
			require.NoError(t, err)
			service := NewDeviceVlanService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))

			_, err = service.UpdateDevice(t.Context(), &vlanpb.UpdateDeviceVlanRequest{
				Name:   tc.device,
				Device: &commonpb.Device{Input: tc.pipelines},
				Vlan:   100,
			})
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			_, err = service.ShowDevice(t.Context(), &vlanpb.ShowDeviceVlanRequest{Name: tc.device})
			require.Equal(t, codes.NotFound, status.Code(err), "a refused update publishes nothing")
		})
	}
}
