package plain

import (
	"fmt"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/devices/plain/controlplane/plainpb/v1"
	vlan "github.com/yanet-platform/yanet2/devices/vlan/controlplane"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
)

// TestUpdateDevice_ReclaimsSupersededDevice verifies that repeated
// UpdateDevice calls do not leak shared-memory arena space.
//
// Each update after the first supersedes the previous generation's device;
// freeing that handle destroys it once it is dangling, so the arena must
// settle after the first supersede instead of decreasing indefinitely.
func TestUpdateDevice_ReclaimsSupersededDevice(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain")
	owner := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	request := &plainpb.UpdateDevicePlainRequest{
		Name:   "d0",
		Device: &commonpb.Device{},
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

// TestUpdateDevice_ReclaimsAcrossMultipleNames verifies that tracking and
// retiring superseded handles works independently per device name.
//
// Two names are created and then updated for two more rounds: every
// update destroys the device it supersedes for its own name, so after
// the first superseding round the arena stops shrinking.
func TestUpdateDevice_ReclaimsAcrossMultipleNames(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain")
	owner := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	names := []string{"d0", "d1"}

	var previousFreeBytes uintptr
	for round := range 3 {
		for _, name := range names {
			_, err := service.UpdateDevice(t.Context(), &plainpb.UpdateDevicePlainRequest{
				Name:   name,
				Device: &commonpb.Device{},
			})
			require.NoError(t, err)
		}

		freeBytes := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
		// The first superseding round is measured before anything was
		// freed against it; every later update destroys the devices it
		// supersedes, so free bytes must hold steady from there on.
		if round > 1 {
			require.Equalf(
				t,
				previousFreeBytes,
				freeBytes,
				"free bytes changed on round %d: %d -> %d",
				round,
				previousFreeBytes,
				freeBytes,
			)
		}
		previousFreeBytes = freeBytes
	}
}

// Test_DevicePlainService_ShowDevice_UnknownName verifies that ShowDevice
// reports NotFound for a name absent from the dataplane device registry.
func Test_DevicePlainService_ShowDevice_UnknownName(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain")
	owner := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))

	resp, err := service.ShowDevice(t.Context(), &plainpb.ShowDevicePlainRequest{Name: "absent"})

	require.Nil(t, resp)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_DevicePlainService_ShowDevice_ReportsLiveBindings verifies that
// ShowDevice follows the latest published generation.
//
// The device is republished with a different binding set between two
// reads, so the second read must report the replacement.
func Test_DevicePlainService_ShowDevice_ReportsLiveBindings(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain")
	owner := attachAgent(t, dataplane, "plain")

	require.NoError(t, cpconfig.UpdatePipelines(
		dataplane.Instance(),
		[]cpconfig.PipelineConfig{{Name: "p-in"}, {Name: "p-out"}},
		cpconfig.WithDelivery(dataplane.Deliver),
	))

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))

	_, err := service.UpdateDevice(t.Context(), &plainpb.UpdateDevicePlainRequest{
		Name: "d0",
		Device: &commonpb.Device{
			Input:  []*commonpb.DevicePipeline{{Name: "p-in", Weight: 3}},
			Output: []*commonpb.DevicePipeline{{Name: "p-out", Weight: 1}},
		},
	})
	require.NoError(t, err)

	resp, err := service.ShowDevice(t.Context(), &plainpb.ShowDevicePlainRequest{Name: "d0"})
	require.NoError(t, err)
	require.True(t, proto.Equal(&commonpb.Device{
		Input:  []*commonpb.DevicePipeline{{Name: "p-in", Weight: 3}},
		Output: []*commonpb.DevicePipeline{{Name: "p-out", Weight: 1}},
	}, resp.GetDevice()))

	_, err = service.UpdateDevice(t.Context(), &plainpb.UpdateDevicePlainRequest{
		Name: "d0",
		Device: &commonpb.Device{
			Output: []*commonpb.DevicePipeline{{Name: "p-out", Weight: 5}},
		},
	})
	require.NoError(t, err)

	resp, err = service.ShowDevice(t.Context(), &plainpb.ShowDevicePlainRequest{Name: "d0"})
	require.NoError(t, err)
	require.True(t, proto.Equal(&commonpb.Device{
		Output: []*commonpb.DevicePipeline{{Name: "p-out", Weight: 5}},
	}, resp.GetDevice()))
}

// Test_DevicePlainService_ShowDevice_IgnoresOtherDeviceTypes verifies that
// ShowDevice reports NotFound for a name registered by a device of a
// different type, exercising the registry type filter.
func Test_DevicePlainService_ShowDevice_IgnoresOtherDeviceTypes(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain", "vlan")

	vlanAgent := attachAgent(t, dataplane, "vlan")

	_, err := vlan.NewDeviceVlanService(vlan.NewBackend(vlanAgent, cpconfig.WithDelivery(dataplane.Deliver))).UpdateDevice(t.Context(), &vlanpb.UpdateDeviceVlanRequest{
		Name:   "v0",
		Device: &commonpb.Device{},
		Vlan:   100,
	})
	require.NoError(t, err)

	plainAgent := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(plainAgent, cpconfig.WithDelivery(dataplane.Deliver)))

	resp, err := service.ShowDevice(t.Context(), &plainpb.ShowDevicePlainRequest{Name: "v0"})

	require.Nil(t, resp)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestDeleteDevice_ReleasesPublishedDevice verifies that deleting a
// device removes it from the dataplane registry and forgets the published
// entry, so the handle is reclaimed rather than left for a later update
// under the same name.
func TestDeleteDevice_ReleasesPublishedDevice(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain")
	owner := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	_, err := service.UpdateDevice(
		t.Context(),
		&plainpb.UpdateDevicePlainRequest{Name: "extra", Device: &commonpb.Device{}},
	)
	require.NoError(t, err)
	_, err = service.ShowDevice(t.Context(), &plainpb.ShowDevicePlainRequest{Name: "extra"})
	require.NoError(t, err)

	require.NoError(t, service.DeleteDevice("extra"))

	_, err = service.ShowDevice(t.Context(), &plainpb.ShowDevicePlainRequest{Name: "extra"})
	require.Equal(t, codes.NotFound, status.Code(err))
	err = service.DeleteDevice("extra")
	require.ErrorIs(t, err, configstore.ErrNotFound)
}

// TestDeleteDevice_RefusedDeleteKeepsEntry verifies that a delete the
// dataplane refuses leaves the published entry in place: the registry
// delete runs before the entry is withdrawn.
func TestDeleteDevice_RefusedDeleteKeepsEntry(t *testing.T) {
	dataplane := newDataplane(t, []string{"d0"}, "plain")
	owner := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	_, err := service.UpdateDevice(
		t.Context(),
		&plainpb.UpdateDevicePlainRequest{Name: "d0", Device: &commonpb.Device{}},
	)
	require.NoError(t, err)

	err = service.DeleteDevice("d0")
	require.ErrorIs(t, err, cerrors.FailedPrecondition)
	err = service.DeleteDevice("d0")
	require.ErrorIs(t, err, cerrors.FailedPrecondition)

	_, err = service.ShowDevice(t.Context(), &plainpb.ShowDevicePlainRequest{Name: "d0"})
	require.NoError(t, err)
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

// Test_DevicePlainService_UpdateDevice_ReportsRefusalStatuses verifies
// that an update the real backend refuses reports the status of the
// refusal's kind and publishes nothing.
//
// An over-long name and a weight past the bound report an invalid
// argument, a pipeline no generation holds a failed precondition and
// exhausted agent memory exhausted resources.
func Test_DevicePlainService_UpdateDevice_ReportsRefusalStatuses(t *testing.T) {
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
			dataplane := newDataplane(t, nil, "plain")
			owner, err := agent.Attach(dataplane.Instance(), "plain", uint64(tc.agentMemory))
			require.NoError(t, err)
			service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))

			_, err = service.UpdateDevice(t.Context(), &plainpb.UpdateDevicePlainRequest{
				Name:   tc.device,
				Device: &commonpb.Device{Input: tc.pipelines},
			})
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			_, err = service.ShowDevice(t.Context(), &plainpb.ShowDevicePlainRequest{Name: tc.device})
			require.Equal(t, codes.NotFound, status.Code(err), "a refused update publishes nothing")
		})
	}
}
