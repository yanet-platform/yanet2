package vxlan_test

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	vxlan "github.com/yanet-platform/yanet2/devices/vxlan/controlplane"
	vxlanfb "github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanfb/v1"
	"github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanshm"
)

// newTunnelRequest returns a valid tunnel with no pipeline assignments.
func newTunnelRequest(name string) *vxlanfb.UpdateDeviceVxlanRequestT {
	return &vxlanfb.UpdateDeviceVxlanRequestT{
		Name:    name,
		Device:  &commonfb.DeviceT{},
		Vni:     4242,
		DstPort: 4789,
		SrcMac:  "02:00:00:00:00:01",
		DstMac:  "02:00:00:00:00:02",
		SrcIp:   "10.0.0.1",
		DstIp:   "10.0.0.2",
	}
}

// updateRequest decodes a tunnel as the service receives it.
func updateRequest(request *vxlanfb.UpdateDeviceVxlanRequestT) *vxlanfb.UpdateDeviceVxlanRequest {
	return fbtest.Receive(vxlanfb.NewUpdateDeviceVxlanRequest(request))
}

// getRequest addresses one published tunnel.
func getRequest(name string) *vxlanfb.GetDeviceVxlanRequest {
	return fbtest.Receive(vxlanfb.NewGetDeviceVxlanRequest(name))
}

// newVxlanBackend attaches a VXLAN agent to a one-worker dataplane.
func newVxlanBackend(t *testing.T, pipelines ...cpconfig.PipelineConfig) (*agent.Agent, vxlan.Backend) {
	t.Helper()

	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(datasize.MB * 32),
		DeviceTypes: []string{"plain", "vxlan"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "vxlan", uint64(datasize.MB*2))
	require.NoError(t, err)

	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	if len(pipelines) != 0 {
		require.NoError(t, cpconfig.UpdatePipelines(dataplane.Instance(), pipelines, delivery))
	}
	return owner, vxlan.NewBackend(owner, delivery)
}

// published reports whether the generation the dataplane publishes now
// holds a vxlan device of the name.
func published(t *testing.T, owner *agent.Agent, name string) bool {
	t.Helper()

	gen, err := owner.Instance.Pin()
	require.NoError(t, err)
	defer gen.Release()

	return gen.LookupDevice("vxlan", name) != nil
}

// Test_UpdateDevice_DrainsSupersededDevices verifies that arena usage
// stabilizes once superseded devices can be reclaimed.
func Test_UpdateDevice_DrainsSupersededDevices(t *testing.T) {
	owner, backend := newVxlanBackend(t)

	service := vxlan.NewDeviceVxlanService(backend)
	request := updateRequest(newTunnelRequest("d0"))

	const updateCount = 32

	var previousFreeBytes uintptr
	for idx := range updateCount {
		_, err := service.UpdateDevice(t.Context(), request)
		require.NoError(t, err)

		freeBytes := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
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

// Test_UpdateDevice_InvalidArguments verifies that direct calls reject
// invalid tunnel fields before publication or integer narrowing.
func Test_UpdateDevice_InvalidArguments(t *testing.T) {
	service := vxlan.NewDeviceVxlanService(nil)

	cases := []struct {
		name   string
		modify func(*vxlanfb.UpdateDeviceVxlanRequestT)
	}{
		{
			name:   "VNI over 24 bits",
			modify: func(request *vxlanfb.UpdateDeviceVxlanRequestT) { request.Vni = 1 << 24 },
		},
		{
			name:   "zero destination port",
			modify: func(request *vxlanfb.UpdateDeviceVxlanRequestT) { request.DstPort = 0 },
		},
		{
			name:   "destination port would wrap to one",
			modify: func(request *vxlanfb.UpdateDeviceVxlanRequestT) { request.DstPort = 65537 },
		},
		{
			name:   "malformed source MAC",
			modify: func(request *vxlanfb.UpdateDeviceVxlanRequestT) { request.SrcMac = "not-a-mac" },
		},
		{
			name: "eight-byte source MAC",
			modify: func(request *vxlanfb.UpdateDeviceVxlanRequestT) {
				request.SrcMac = "02:00:00:00:00:00:00:01"
			},
		},
		{
			name:   "malformed destination MAC",
			modify: func(request *vxlanfb.UpdateDeviceVxlanRequestT) { request.DstMac = "02:00:00:zz:00:02" },
		},
		{
			name:   "IPv6 source address",
			modify: func(request *vxlanfb.UpdateDeviceVxlanRequestT) { request.SrcIp = "2001:db8::1" },
		},
		{
			name:   "malformed source address",
			modify: func(request *vxlanfb.UpdateDeviceVxlanRequestT) { request.SrcIp = "10.0.0" },
		},
		{
			name:   "IPv6 destination address",
			modify: func(request *vxlanfb.UpdateDeviceVxlanRequestT) { request.DstIp = "::1" },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := newTunnelRequest("d0")
			tc.modify(request)

			response, err := service.UpdateDevice(t.Context(), updateRequest(request))
			require.Nil(t, response)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

// Test_UpdateDevice_NameLengthBoundary verifies that the longest device
// name fitting the native registry survives a round trip.
func Test_UpdateDevice_NameLengthBoundary(t *testing.T) {
	_, backend := newVxlanBackend(t)

	service := vxlan.NewDeviceVxlanService(backend)

	longest := strings.Repeat("d", commonfb.MaxDeviceNameLen-1)
	request := updateRequest(newTunnelRequest(longest))
	require.NoError(t, request.Validate())
	_, err := service.UpdateDevice(t.Context(), request)
	require.NoError(t, err)

	response, err := service.GetDevice(t.Context(), getRequest(longest))
	require.NoError(t, err)
	require.Equal(t, longest, string(fbtest.Receive(response).Name()))
}

// Test_UpdateDevice_ConcurrentUpdates verifies that concurrent callers cannot
// publish interleaved generations or free a device still referenced by a
// live generation.
func Test_UpdateDevice_ConcurrentUpdates(t *testing.T) {
	_, backend := newVxlanBackend(t)

	service := vxlan.NewDeviceVxlanService(backend)

	const goroutineCount = 4
	const updateCount = 8

	var group errgroup.Group
	for idx := range goroutineCount {
		group.Go(func() error {
			name := "d1"
			if idx%2 == 0 {
				name = "d0"
			}
			for round := range updateCount {
				if _, err := service.UpdateDevice(t.Context(), updateRequest(newTunnelRequest(name))); err != nil {
					return fmt.Errorf("update %s round %d: %w", name, round, err)
				}
			}
			return nil
		})
	}
	require.NoError(t, group.Wait())
}

// Test_GetDevice_UnknownName verifies that an unknown tunnel returns NotFound.
func Test_GetDevice_UnknownName(t *testing.T) {
	service := vxlan.NewDeviceVxlanService(nil)

	response, err := service.GetDevice(t.Context(), getRequest("missing"))
	require.Nil(t, response)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_GetDevice_RoundTrip verifies that the published state owns its
// bindings and serves canonical addresses after the receive buffer is reused.
func Test_GetDevice_RoundTrip(t *testing.T) {
	_, backend := newVxlanBackend(t, cpconfig.PipelineConfig{Name: "in"}, cpconfig.PipelineConfig{Name: "out"})
	service := vxlan.NewDeviceVxlanService(backend)
	tunnel := newTunnelRequest("d0")
	tunnel.SrcMac = "02-00-00-00-00-AA"
	tunnel.Device = &commonfb.DeviceT{
		Input:  []*commonfb.DevicePipelineT{{Name: "in", Weight: 65535}},
		Output: []*commonfb.DevicePipelineT{{Name: "out", Weight: 0}},
	}
	update := updateRequest(tunnel)
	_, err := service.UpdateDevice(t.Context(), update)
	require.NoError(t, err)
	clear(update.Table().Bytes)

	response, err := service.GetDevice(t.Context(), getRequest("d0"))
	require.NoError(t, err)
	actual := fbtest.Receive(response).UnPack()
	require.Equal(t, "d0", actual.Name)
	require.Equal(t, uint32(4242), actual.Vni)
	require.Equal(t, uint32(4789), actual.DstPort)
	require.Equal(t, "02:00:00:00:00:aa", actual.SrcMac)
	require.Equal(t, "02:00:00:00:00:02", actual.DstMac)
	require.Equal(t, "10.0.0.1", actual.SrcIp)
	require.Equal(t, "10.0.0.2", actual.DstIp)
	require.Equal(t, tunnel.Device, actual.Device)
}

// Test_GetDevice_ReflectsLatestUpdate verifies that a replacement changes
// the whole tunnel and preserves the distinction between absent and empty bindings.
func Test_GetDevice_ReflectsLatestUpdate(t *testing.T) {
	_, backend := newVxlanBackend(t)
	service := vxlan.NewDeviceVxlanService(backend)
	first := newTunnelRequest("d0")
	second := &vxlanfb.UpdateDeviceVxlanRequestT{
		Name:    "d0",
		Vni:     0,
		DstPort: 65535,
		SrcMac:  "02:00:00:00:00:11",
		DstMac:  "02:00:00:00:00:12",
		SrcIp:   "10.0.1.1",
		DstIp:   "10.0.1.2",
	}
	for _, tunnel := range []*vxlanfb.UpdateDeviceVxlanRequestT{first, second} {
		_, err := service.UpdateDevice(t.Context(), updateRequest(tunnel))
		require.NoError(t, err)
		response, err := service.GetDevice(t.Context(), getRequest("d0"))
		require.NoError(t, err)
		actual := fbtest.Receive(response)
		require.Equal(t, tunnel.Vni, actual.Vni())
		require.Equal(t, tunnel.DstPort, actual.DstPort())
		require.Equal(t, tunnel.SrcMac, string(actual.SrcMac()))
		require.Equal(t, tunnel.DstMac, string(actual.DstMac()))
		require.Equal(t, tunnel.SrcIp, string(actual.SrcIp()))
		require.Equal(t, tunnel.DstIp, string(actual.DstIp()))
		require.Equal(t, tunnel.Device != nil, actual.Device(nil) != nil)
	}
}

// Test_GetDevice_ConcurrentWithUpdates verifies that a concurrent read
// returns the VNI and MAC addresses from one generation.
func Test_GetDevice_ConcurrentWithUpdates(t *testing.T) {
	_, backend := newVxlanBackend(t)

	service := vxlan.NewDeviceVxlanService(backend)

	first := newTunnelRequest("d0")
	first.Vni = 100
	first.SrcMac = "02:00:00:00:00:11"
	first.DstMac = "02:00:00:00:00:12"

	second := newTunnelRequest("d0")
	second.Vni = 200
	second.SrcMac = "02:00:00:00:00:21"
	second.DstMac = "02:00:00:00:00:22"

	_, err := service.UpdateDevice(t.Context(), updateRequest(first))
	require.NoError(t, err)

	var group errgroup.Group
	group.Go(func() error {
		for round := range 16 {
			request := first
			if round%2 == 1 {
				request = second
			}
			if _, err := service.UpdateDevice(t.Context(), updateRequest(request)); err != nil {
				return fmt.Errorf("update round %d: %w", round, err)
			}
		}
		return nil
	})
	group.Go(func() error {
		for range 16 {
			response, err := service.GetDevice(t.Context(), getRequest("d0"))
			if err != nil {
				return fmt.Errorf("get: %w", err)
			}
			actual := fbtest.Receive(response)
			expected := first
			if actual.Vni() == second.Vni {
				expected = second
			}
			if actual.Vni() != expected.Vni ||
				string(actual.SrcMac()) != expected.SrcMac ||
				string(actual.DstMac()) != expected.DstMac {
				return fmt.Errorf("inconsistent tunnel: %+v", actual.UnPack())
			}
		}
		return nil
	})
	require.NoError(t, group.Wait())
}

// Test_DeleteDevice_ReleasesPublishedDevice verifies that deletion
// removes the tunnel from both the dataplane and subsequent reads.
func Test_DeleteDevice_ReleasesPublishedDevice(t *testing.T) {
	owner, backend := newVxlanBackend(t)

	service := vxlan.NewDeviceVxlanService(backend)
	_, err := service.UpdateDevice(t.Context(), updateRequest(newTunnelRequest("t0")))
	require.NoError(t, err)
	_, err = service.GetDevice(t.Context(), getRequest("t0"))
	require.NoError(t, err)
	require.True(t, published(t, owner, "t0"))

	require.NoError(t, service.DeleteDevice("t0"))

	require.False(t, published(t, owner, "t0"))
	_, err = service.GetDevice(t.Context(), getRequest("t0"))
	require.Equal(t, codes.NotFound, status.Code(err))
	err = service.DeleteDevice("t0")
	require.ErrorIs(t, err, configstore.ErrNotFound)
}

// Test_DeviceVxlanService_UpdateDevice_ReportsRefusalStatuses verifies that
// backend errors retain their status and leave the device unpublished.
func Test_DeviceVxlanService_UpdateDevice_ReportsRefusalStatuses(t *testing.T) {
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
			device:      strings.Repeat("t", 128),
			code:        codes.InvalidArgument,
		},
		{
			name:        "weight past the bound",
			agentMemory: 2 * datasize.MB,
			device:      "t0",
			pipelines:   []*commonfb.DevicePipelineT{{Name: "p0", Weight: 65536}},
			code:        codes.InvalidArgument,
		},
		{
			name:        "missing pipeline",
			agentMemory: 2 * datasize.MB,
			device:      "t0",
			pipelines:   []*commonfb.DevicePipelineT{{Name: "absent", Weight: 1}},
			code:        codes.FailedPrecondition,
		},
		{
			name:        "agent memory exhausted",
			agentMemory: 64 * datasize.KB,
			device:      "t0",
			pipelines:   many,
			code:        codes.ResourceExhausted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane := nativetest.NewDataplane(t, nativetest.Config{
				CPMemory:    uint64(datasize.MB * 32),
				DeviceTypes: []string{"vxlan"},
			})
			owner, err := agent.Attach(dataplane.Instance(), "vxlan", uint64(tc.agentMemory))
			require.NoError(t, err)
			service := vxlan.NewDeviceVxlanService(vxlan.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
			request := newTunnelRequest(tc.device)
			request.Device = &commonfb.DeviceT{Input: tc.pipelines}

			_, err = service.UpdateDevice(t.Context(), updateRequest(request))
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			require.False(t, published(t, owner, tc.device), "a refused update publishes nothing")
		})
	}
}

// Test_Backend_Update_RejectsInvalidDevice verifies that an out-of-range VNI
// returns the native invalid-device cause and leaves the tunnel unpublished.
func Test_Backend_Update_RejectsInvalidDevice(t *testing.T) {
	owner, backend := newVxlanBackend(t)
	settings := vxlanshm.Settings{
		VNI:     1 << 24,
		DstPort: 4789,
		SrcIP:   netip.MustParseAddr("10.0.0.1"),
		DstIP:   netip.MustParseAddr("10.0.0.2"),
	}

	_, err := backend.Update("t0", vxlan.DeviceState{Settings: settings})

	require.ErrorIs(t, err, vxlanshm.ErrInvalidDevice)
	require.False(t, published(t, owner, "t0"))
}
