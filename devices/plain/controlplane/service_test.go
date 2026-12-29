package plain

import (
	"fmt"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	vlan "github.com/yanet-platform/yanet2/devices/vlan/controlplane"
	vlanfb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanfb/v1"
)

// Test_Plain_ReclaimsSupersededDevice verifies that repeated publications
// stop consuming arena space after the first replacement.
func Test_Plain_ReclaimsSupersededDevice(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain")
	owner := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	request := fbtest.Receive(plainfb.NewUpdateDevicePlainRequest("d0", nil))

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

// Test_Plain_ReclaimsAcrossMultipleNames verifies that replacing two
// ports reclaims the previous allocation of each port independently.
func Test_Plain_ReclaimsAcrossMultipleNames(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain")
	owner := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	names := []string{"d0", "d1"}

	var previousFreeBytes uintptr
	for round := range 3 {
		for _, name := range names {
			_, err := service.UpdateDevice(t.Context(), fbtest.Receive(plainfb.NewUpdateDevicePlainRequest(name, nil)))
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

// Test_DevicePlainService_ShowDevice_UnknownName verifies that a read
// reports NotFound for a name absent from the dataplane device registry.
func Test_DevicePlainService_ShowDevice_UnknownName(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain")
	owner := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))

	resp, err := service.ShowDevice(t.Context(), fbtest.Receive(plainfb.NewShowDevicePlainRequest("absent")))

	require.Nil(t, resp)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_DevicePlainService_ShowDevice_ReportsLiveBindings verifies that
// reads follow replacements and a missing device table clears both sides.
func Test_DevicePlainService_ShowDevice_ReportsLiveBindings(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain")
	owner := attachAgent(t, dataplane, "plain")

	require.NoError(t, cpconfig.UpdatePipelines(
		dataplane.Instance(),
		[]cpconfig.PipelineConfig{{Name: "p-in"}, {Name: "p-out"}, {Name: "before-in"}, {Name: "before-out"}},
		cpconfig.WithDelivery(dataplane.Deliver),
	))

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))

	for _, device := range []*commonfb.DeviceT{
		{
			Input:  []*commonfb.DevicePipelineT{{Name: "p-in", Weight: 3}},
			Output: []*commonfb.DevicePipelineT{{Name: "p-out", Weight: 1}},
		},
		{
			Input:  []*commonfb.DevicePipelineT{{Name: "before-in", BeforeSelection: true}, {Name: "p-in", Weight: 65535}},
			Output: []*commonfb.DevicePipelineT{{Name: "before-out", BeforeSelection: true}, {Name: "p-out", Weight: 1}},
		},
		{Output: []*commonfb.DevicePipelineT{{Name: "p-out", Weight: 5}}},
		nil,
	} {
		update := fbtest.Receive(plainfb.NewUpdateDevicePlainRequest("d0", device))
		_, err := service.UpdateDevice(t.Context(), update)
		require.NoError(t, err)

		request := fbtest.Receive(plainfb.NewShowDevicePlainRequest("d0"))
		response, err := service.ShowDevice(t.Context(), request)
		require.NoError(t, err)
		actual := fbtest.Receive(response).Device(nil)
		require.NotNil(t, actual)
		if device == nil {
			require.Zero(t, actual.InputLength())
			require.Zero(t, actual.OutputLength())
		} else {
			require.Equal(t, update.Device(nil).UnPack(), actual.UnPack())
		}
	}
}

// Test_DevicePlainService_ShowDevice_IgnoresOtherDeviceTypes verifies that
// a lookup by name alone cannot expose a device of another type.
func Test_DevicePlainService_ShowDevice_IgnoresOtherDeviceTypes(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain", "vlan")

	vlanAgent := attachAgent(t, dataplane, "vlan")

	other := vlan.NewDeviceVlanService(vlan.NewBackend(vlanAgent, cpconfig.WithDelivery(dataplane.Deliver)))
	_, err := other.UpdateDevice(t.Context(), fbtest.Receive(vlanfb.NewUpdateDeviceVlanRequest("v0", nil, 100)))
	require.NoError(t, err)

	plainAgent := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(plainAgent, cpconfig.WithDelivery(dataplane.Deliver)))

	resp, err := service.ShowDevice(t.Context(), fbtest.Receive(plainfb.NewShowDevicePlainRequest("v0")))

	require.Nil(t, resp)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_Plain_DeleteDevice_ReleasesPublishedDevice verifies that a deletion
// removes the port from the registry and releases its handle.
func Test_Plain_DeleteDevice_ReleasesPublishedDevice(t *testing.T) {
	dataplane := newDataplane(t, nil, "plain")
	owner := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	_, err := service.UpdateDevice(
		t.Context(),
		fbtest.Receive(plainfb.NewUpdateDevicePlainRequest("extra", nil)),
	)
	require.NoError(t, err)
	_, err = service.ShowDevice(t.Context(), fbtest.Receive(plainfb.NewShowDevicePlainRequest("extra")))
	require.NoError(t, err)

	require.NoError(t, service.DeleteDevice("extra"))

	_, err = service.ShowDevice(t.Context(), fbtest.Receive(plainfb.NewShowDevicePlainRequest("extra")))
	require.Equal(t, codes.NotFound, status.Code(err))
	err = service.DeleteDevice("extra")
	require.ErrorIs(t, err, configstore.ErrNotFound)
}

// Test_Plain_DeleteDevice_RefusedDeleteKeepsEntry verifies that a refused
// deletion preserves the published port.
func Test_Plain_DeleteDevice_RefusedDeleteKeepsEntry(t *testing.T) {
	dataplane := newDataplane(t, []string{"d0"}, "plain")
	owner := attachAgent(t, dataplane, "plain")

	service := NewDevicePlainService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	_, err := service.UpdateDevice(
		t.Context(),
		fbtest.Receive(plainfb.NewUpdateDevicePlainRequest("d0", nil)),
	)
	require.NoError(t, err)

	err = service.DeleteDevice("d0")
	require.ErrorIs(t, err, cpconfig.ErrTopologyDevice)
	err = service.DeleteDevice("d0")
	require.ErrorIs(t, err, cpconfig.ErrTopologyDevice)

	_, err = service.ShowDevice(t.Context(), fbtest.Receive(plainfb.NewShowDevicePlainRequest("d0")))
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
	many := make([]*commonfb.DevicePipelineT, 4096)
	for idx := range many {
		many[idx] = &commonfb.DevicePipelineT{Name: fmt.Sprintf("pipeline-%d", idx), Weight: 1}
	}

	cases := []struct {
		name        string
		agentMemory datasize.ByteSize
		device      string
		pipelines   []*commonfb.DevicePipelineT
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
			pipelines:   []*commonfb.DevicePipelineT{{Name: "p0", Weight: 65536}},
			code:        codes.InvalidArgument,
		},
		{
			name:        "weighted first stage",
			agentMemory: 2 * datasize.MB,
			device:      "d0",
			pipelines:   []*commonfb.DevicePipelineT{{Name: "p0", BeforeSelection: true, Weight: 1}},
			code:        codes.InvalidArgument,
		},
		{
			name:        "misplaced first stage",
			agentMemory: 2 * datasize.MB,
			device:      "d0",
			pipelines:   []*commonfb.DevicePipelineT{{Name: "p0", Weight: 1}, {Name: "p1", BeforeSelection: true}},
			code:        codes.InvalidArgument,
		},
		{
			name:        "missing pipeline",
			agentMemory: 2 * datasize.MB,
			device:      "d0",
			pipelines:   []*commonfb.DevicePipelineT{{Name: "absent", Weight: 1}},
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

			_, err = service.UpdateDevice(t.Context(), fbtest.Receive(
				plainfb.NewUpdateDevicePlainRequest(tc.device, &commonfb.DeviceT{Input: tc.pipelines}),
			))
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			_, err = service.ShowDevice(t.Context(), fbtest.Receive(plainfb.NewShowDevicePlainRequest(tc.device)))
			require.Equal(t, codes.NotFound, status.Code(err), "a refused update publishes nothing")
		})
	}
}
