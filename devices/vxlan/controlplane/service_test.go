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

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	vxlan "github.com/yanet-platform/yanet2/devices/vxlan/controlplane"
	"github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanpb/v1"
	"github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanshm"
)

// newTunnelRequest builds a valid UpdateDevice request for the given name.
//
// The tests run without any registered pipelines, so the device carries no
// pipeline bindings.
func newTunnelRequest(name string) *vxlanpb.UpdateDeviceVxlanRequest {
	return &vxlanpb.UpdateDeviceVxlanRequest{
		Name:    name,
		Device:  &commonpb.Device{},
		Vni:     4242,
		DstPort: 4789,
		SrcMac:  "02:00:00:00:00:01",
		DstMac:  "02:00:00:00:00:02",
		SrcIp:   "10.0.0.1",
		DstIp:   "10.0.0.2",
	}
}

// newVxlanBackend returns the real backend over a 2 MB vxlan agent, with
// the agent, attached to a one-worker dataplane that loads the plain and
// vxlan devices.
func newVxlanBackend(t *testing.T) (*agent.Agent, vxlan.Backend) {
	t.Helper()

	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(datasize.MB * 32),
		DeviceTypes: []string{"plain", "vxlan"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "vxlan", uint64(datasize.MB*2))
	require.NoError(t, err)

	return owner, vxlan.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver))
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

// TestUpdateDevice_DrainsSupersededDevices verifies that repeated
// UpdateDevice calls do not leak shared-memory arena space.
//
// Each update after the first supersedes the previous generation's device;
// freeing that handle destroys it once it is dangling, so the arena must
// settle after the first supersede instead of decreasing indefinitely.
func TestUpdateDevice_DrainsSupersededDevices(t *testing.T) {
	owner, backend := newVxlanBackend(t)

	service := vxlan.NewDeviceVxlanService(backend)
	request := newTunnelRequest("d0")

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

// TestUpdateDevice_InvalidArguments verifies that malformed tunnel fields are
// rejected before any shared-memory call.
//
// The service holds a nil backend, so a request that reached the backend
// would panic instead of failing a validation assertion.
func TestUpdateDevice_InvalidArguments(t *testing.T) {
	service := vxlan.NewDeviceVxlanService(nil)

	cases := []struct {
		name   string
		modify func(*vxlanpb.UpdateDeviceVxlanRequest)
	}{
		{
			name:   "vni_over_24_bits",
			modify: func(request *vxlanpb.UpdateDeviceVxlanRequest) { request.Vni = 1 << 24 },
		},
		{
			name:   "zero_dst_port",
			modify: func(request *vxlanpb.UpdateDeviceVxlanRequest) { request.DstPort = 0 },
		},
		{
			name:   "dst_port_over_16_bits",
			modify: func(request *vxlanpb.UpdateDeviceVxlanRequest) { request.DstPort = 65536 },
		},
		{
			name:   "unparseable_src_mac",
			modify: func(request *vxlanpb.UpdateDeviceVxlanRequest) { request.SrcMac = "not-a-mac" },
		},
		{
			name: "eui64_src_mac",
			modify: func(request *vxlanpb.UpdateDeviceVxlanRequest) {
				request.SrcMac = "02:00:00:00:00:00:00:01"
			},
		},
		{
			name:   "unparseable_dst_mac",
			modify: func(request *vxlanpb.UpdateDeviceVxlanRequest) { request.DstMac = "02:00:00:zz:00:02" },
		},
		{
			name:   "ipv6_src_ip",
			modify: func(request *vxlanpb.UpdateDeviceVxlanRequest) { request.SrcIp = "2001:db8::1" },
		},
		{
			name:   "unparseable_src_ip",
			modify: func(request *vxlanpb.UpdateDeviceVxlanRequest) { request.SrcIp = "10.0.0" },
		},
		{
			name:   "ipv6_dst_ip",
			modify: func(request *vxlanpb.UpdateDeviceVxlanRequest) { request.DstIp = "::1" },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := newTunnelRequest("d0")
			tc.modify(request)

			response, err := service.UpdateDevice(t.Context(), request)
			require.Nil(t, response)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

// TestUpdateDevice_NameLengthBoundary verifies that the longest name the
// C device configuration can carry without truncation is accepted and
// served back, while the pb validation rejects one byte more.
func TestUpdateDevice_NameLengthBoundary(t *testing.T) {
	_, backend := newVxlanBackend(t)

	service := vxlan.NewDeviceVxlanService(backend)

	longest := strings.Repeat("d", commonpb.MaxDeviceNameLen-1)
	request := newTunnelRequest(longest)
	require.NoError(t, request.Validate())
	_, err := service.UpdateDevice(t.Context(), request)
	require.NoError(t, err)

	response, err := service.GetDevice(
		t.Context(),
		&vxlanpb.GetDeviceVxlanRequest{Name: longest},
	)
	require.NoError(t, err)
	require.Equal(t, longest, response.GetName())

	overlong := strings.Repeat("d", commonpb.MaxDeviceNameLen)
	overlongRequest := newTunnelRequest(overlong)
	require.EqualError(
		t,
		overlongRequest.Validate(),
		"name must be shorter than 80 bytes",
	)
}

// TestUpdateDevice_ConcurrentUpdates verifies that concurrent callers cannot
// publish interleaved generations or free a device still referenced by a
// live generation.
func TestUpdateDevice_ConcurrentUpdates(t *testing.T) {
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
				if _, err := service.UpdateDevice(t.Context(), newTunnelRequest(name)); err != nil {
					return fmt.Errorf("update %s round %d: %w", name, round, err)
				}
			}
			return nil
		})
	}
	require.NoError(t, group.Wait())
}

// TestGetDevice_UnknownName verifies that a GetDevice for a name nothing
// was published under reports not found.
func TestGetDevice_UnknownName(t *testing.T) {
	service := vxlan.NewDeviceVxlanService(nil)

	response, err := service.GetDevice(
		t.Context(),
		&vxlanpb.GetDeviceVxlanRequest{Name: "missing"},
	)
	require.Nil(t, response)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestGetDevice_RoundTrip verifies that GetDevice echoes exactly the
// settings of the accepted UpdateDevice call.
//
// The tests run without any registered pipelines, so a published device
// cannot carry pipeline bindings; the mutation step below still verifies the
// cached Device is a snapshot, not an alias of the request.
func TestGetDevice_RoundTrip(t *testing.T) {
	_, backend := newVxlanBackend(t)

	service := vxlan.NewDeviceVxlanService(backend)

	request := newTunnelRequest("d0")
	_, err := service.UpdateDevice(t.Context(), request)
	require.NoError(t, err)

	// Mutating the request after the update must not leak into the cache.
	request.SrcMac = "02:00:00:00:00:03"
	request.Device = &commonpb.Device{
		Input: []*commonpb.DevicePipeline{{Name: "mutated", Weight: 1}},
	}

	response, err := service.GetDevice(t.Context(), &vxlanpb.GetDeviceVxlanRequest{Name: "d0"})
	require.NoError(t, err)
	require.Equal(t, "d0", response.GetName())
	require.Equal(t, uint32(4242), response.GetVni())
	require.Equal(t, uint32(4789), response.GetDstPort())
	require.Equal(t, "02:00:00:00:00:01", response.GetSrcMac())
	require.Equal(t, "02:00:00:00:00:02", response.GetDstMac())
	require.Equal(t, "10.0.0.1", response.GetSrcIp())
	require.Equal(t, "10.0.0.2", response.GetDstIp())
	require.Empty(t, response.GetDevice().GetInput())
	require.Empty(t, response.GetDevice().GetOutput())
}

// TestGetDevice_ReflectsLatestUpdate verifies that a second UpdateDevice
// fully replaces what GetDevice serves.
func TestGetDevice_ReflectsLatestUpdate(t *testing.T) {
	_, backend := newVxlanBackend(t)

	service := vxlan.NewDeviceVxlanService(backend)

	first := newTunnelRequest("d0")
	first.Vni = 100
	first.DstPort = 1000
	first.SrcMac = "02:00:00:00:00:11"
	first.DstMac = "02:00:00:00:00:12"
	first.SrcIp = "10.0.1.1"
	first.DstIp = "10.0.1.2"

	second := newTunnelRequest("d0")
	second.Vni = 200
	second.DstPort = 2000
	second.SrcMac = "02:00:00:00:00:21"
	second.DstMac = "02:00:00:00:00:22"
	second.SrcIp = "10.0.2.1"
	second.DstIp = "10.0.2.2"

	_, err := service.UpdateDevice(t.Context(), first)
	require.NoError(t, err)

	response, err := service.GetDevice(t.Context(), &vxlanpb.GetDeviceVxlanRequest{Name: "d0"})
	require.NoError(t, err)
	require.Equal(t, uint32(100), response.GetVni())
	require.Equal(t, uint32(1000), response.GetDstPort())
	require.Equal(t, "02:00:00:00:00:11", response.GetSrcMac())
	require.Equal(t, "10.0.1.2", response.GetDstIp())

	_, err = service.UpdateDevice(t.Context(), second)
	require.NoError(t, err)

	response, err = service.GetDevice(t.Context(), &vxlanpb.GetDeviceVxlanRequest{Name: "d0"})
	require.NoError(t, err)
	require.Equal(t, uint32(200), response.GetVni())
	require.Equal(t, uint32(2000), response.GetDstPort())
	require.Equal(t, "02:00:00:00:00:21", response.GetSrcMac())
	require.Equal(t, "10.0.2.2", response.GetDstIp())
}

// TestGetDevice_ConcurrentWithUpdates verifies that a GetDevice racing an
// UpdateDevice on the same name always serves one published generation
// whole, never a torn mix of two.
func TestGetDevice_ConcurrentWithUpdates(t *testing.T) {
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

	_, err := service.UpdateDevice(t.Context(), first)
	require.NoError(t, err)

	var group errgroup.Group
	group.Go(func() error {
		for round := range 16 {
			request := first
			if round%2 == 1 {
				request = second
			}
			if _, err := service.UpdateDevice(t.Context(), request); err != nil {
				return fmt.Errorf("update round %d: %w", round, err)
			}
		}
		return nil
	})
	group.Go(func() error {
		for range 16 {
			response, err := service.GetDevice(
				t.Context(),
				&vxlanpb.GetDeviceVxlanRequest{Name: "d0"},
			)
			if err != nil {
				return fmt.Errorf("get: %w", err)
			}
			switch response.GetVni() {
			case 100:
				if response.GetSrcMac() != first.SrcMac || response.GetDstMac() != first.DstMac {
					return fmt.Errorf("torn generation: vni 100 with macs %q/%q",
						response.GetSrcMac(), response.GetDstMac())
				}
			case 200:
				if response.GetSrcMac() != second.SrcMac || response.GetDstMac() != second.DstMac {
					return fmt.Errorf("torn generation: vni 200 with macs %q/%q",
						response.GetSrcMac(), response.GetDstMac())
				}
			default:
				return fmt.Errorf("unexpected vni %d", response.GetVni())
			}
		}
		return nil
	})
	require.NoError(t, group.Wait())
}

// TestDeleteDevice_ReleasesPublishedDevice verifies that deleting a
// device removes it from the dataplane registry and forgets the published
// entry, so a read of the name reports not found rather than serving the
// retired configuration.
func TestDeleteDevice_ReleasesPublishedDevice(t *testing.T) {
	owner, backend := newVxlanBackend(t)

	service := vxlan.NewDeviceVxlanService(backend)
	_, err := service.UpdateDevice(t.Context(), newTunnelRequest("t0"))
	require.NoError(t, err)
	_, err = service.GetDevice(t.Context(), &vxlanpb.GetDeviceVxlanRequest{Name: "t0"})
	require.NoError(t, err)
	require.True(t, published(t, owner, "t0"))

	require.NoError(t, service.DeleteDevice("t0"))

	require.False(t, published(t, owner, "t0"))
	_, err = service.GetDevice(t.Context(), &vxlanpb.GetDeviceVxlanRequest{Name: "t0"})
	require.Equal(t, codes.NotFound, status.Code(err))
	err = service.DeleteDevice("t0")
	require.ErrorIs(t, err, configstore.ErrNotFound)
}

// Test_DeviceVxlanService_UpdateDevice_ReportsRefusalStatuses verifies
// that an update the real backend refuses reports the status of the
// refusal's kind and publishes nothing.
//
// An over-long name and a weight past the bound report an invalid
// argument, a pipeline no generation holds a failed precondition and
// exhausted agent memory exhausted resources.
func Test_DeviceVxlanService_UpdateDevice_ReportsRefusalStatuses(t *testing.T) {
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
			device:      strings.Repeat("t", 128),
			code:        codes.InvalidArgument,
		},
		{
			name:        "weight past the bound",
			agentMemory: 2 * datasize.MB,
			device:      "t0",
			pipelines:   []*commonpb.DevicePipeline{{Name: "p0", Weight: 65536}},
			code:        codes.InvalidArgument,
		},
		{
			name:        "missing pipeline",
			agentMemory: 2 * datasize.MB,
			device:      "t0",
			pipelines:   []*commonpb.DevicePipeline{{Name: "absent", Weight: 1}},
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
			request.Device = &commonpb.Device{Input: tc.pipelines}

			_, err = service.UpdateDevice(t.Context(), request)
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			require.False(t, published(t, owner, tc.device), "a refused update publishes nothing")
		})
	}
}

// Test_Backend_Update_ReportsRefusedSettingsAsInvalid verifies that tunnel
// settings the real backend refuses report an invalid argument and
// publish nothing.
//
// The service checks the settings itself, so only a direct update reaches
// the backend's refusal.
func Test_Backend_Update_ReportsRefusedSettingsAsInvalid(t *testing.T) {
	owner, backend := newVxlanBackend(t)
	settings := vxlanshm.Settings{
		VNI:     1 << 24,
		DstPort: 4789,
		SrcIP:   netip.MustParseAddr("10.0.0.1"),
		DstIP:   netip.MustParseAddr("10.0.0.2"),
	}

	_, err := backend.Update("t0", vxlan.DeviceState{Settings: settings})

	require.Equal(t, codes.InvalidArgument, status.Code(crud.PublishError("t0", err)), "error: %v", err)
	require.False(t, published(t, owner, "t0"))
}
