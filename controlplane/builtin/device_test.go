package builtin_test

import (
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	cplain "github.com/yanet-platform/yanet2/devices/plain/bindings/go/cplain"
	plain "github.com/yanet-platform/yanet2/devices/plain/controlplane"
	plainpb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainpb/v1"
	trafgen "github.com/yanet-platform/yanet2/devices/trafgen/controlplane"
	vlan "github.com/yanet-platform/yanet2/devices/vlan/controlplane"
	vxlan "github.com/yanet-platform/yanet2/devices/vxlan/controlplane"
)

// The device modules own the handles a Device service delete reclaims;
// the assertions pin the owner contract to each module wrapper the
// director wires.
var (
	_ builtin.DeviceOwner = (*plain.DevicePlainDevice)(nil)
	_ builtin.DeviceOwner = (*vlan.DeviceVlanDevice)(nil)
	_ builtin.DeviceOwner = (*trafgen.TrafgenDevice)(nil)
	_ builtin.DeviceOwner = (*vxlan.DeviceVxlanDevice)(nil)
)

// newDeviceHarness builds a one-instance in-process dataplane harness with
// a single predefined topology device "d0" of type "plain" and registers
// its teardown.
func newDeviceHarness(t *testing.T) *dataplaneut.Harness {
	t.Helper()

	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(datasize.MB * 32),
		DPMemory:      uint64(datasize.MB * 4),
		WorkerCount:   1,
		Devices:       []string{"d0"},
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	return harness
}

// deviceNames returns the names of the devices the harness's dataplane
// publishes now, in registry order.
func deviceNames(t *testing.T, harness *dataplaneut.Harness) []string {
	t.Helper()

	gen, err := harness.NativeInstance(t).Pin()
	require.NoError(t, err)
	defer gen.Release()

	var names []string
	for _, device := range gen.Devices() {
		names = append(names, device.Name)
	}
	return names
}

// newDeviceService returns a Device service over the harness's dataplane
// with the owners, delivering what its own deletes publish.
func newDeviceService(t *testing.T, harness *dataplaneut.Harness, owners ...builtin.DeviceOwner) *builtin.Device {
	t.Helper()

	return builtin.NewDevice(
		harness.NativeInstance(t),
		deviceOwnerPath,
		owners,
		cpconfig.WithDelivery(harness.NativeDelivery(t)),
	)
}

// Test_Device_List_ReportsDevicesInRegistryOrder verifies that List
// reports every device the dataplane publishes with its type and registry
// index, the topology device first.
func Test_Device_List_ReportsDevicesInRegistryOrder(t *testing.T) {
	harness := newDeviceHarness(t)
	agent, err := harness.SharedMemory().AgentAttach("plain", 0, datasize.MB*4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })
	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{Name: "extra"})
	svc := newDeviceService(t, harness)

	response, err := svc.List(t.Context(), &ynpb.ListDevicesRequest{})
	require.NoError(t, err)

	want := []*ynpb.DeviceId{
		{Type: "plain", Name: "d0", Index: 0},
		{Type: "plain", Name: "extra", Index: 1},
	}
	require.Len(t, response.GetIds(), len(want))
	for idx := range want {
		require.True(t, proto.Equal(want[idx], response.GetIds()[idx]), "device %d: %v", idx, response.GetIds()[idx])
	}
}

// Test_Device_Delete_RemovesDevice verifies that Delete removes a
// non-topology device from the dataplane registry while leaving the
// predefined topology device in place.
func Test_Device_Delete_RemovesDevice(t *testing.T) {
	harness := newDeviceHarness(t)
	shm := harness.SharedMemory()

	agent, err := shm.AgentAttach("plain", 0, datasize.MB*4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{Name: "extra"})
	require.Contains(t, deviceNames(t, harness), "extra")

	svc := newDeviceService(t, harness)

	_, err = svc.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	names := deviceNames(t, harness)
	require.NotContains(t, names, "extra")
	require.Contains(t, names, "d0")
}

// Test_Device_DirectUpdate_RejectsOverBoundWeightSum verifies that a device
// whose pipeline weights each pass the config setter but exceed the
// documented bound in sum is rejected at execution-context sizing when the
// update reaches the config layer through the direct FFI path.
func Test_Device_DirectUpdate_RejectsOverBoundWeightSum(t *testing.T) {
	harness := newDeviceHarness(t)

	agent, err := harness.SharedMemory().AgentAttach("device-weight", 0, datasize.MB*4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	device, err := cplain.NewDeviceConfig(
		agent,
		"heavy",
		[]cplain.Pipeline{
			{Name: "p0", Weight: 40000},
			{Name: "p1", Weight: 40000},
		},
		nil,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = device.Free() })

	require.ErrorContains(
		t,
		agent.UpdateDevices([]ffi.ShmDeviceConfig{device.AsFFIDevice()}),
		"exceeds the maximum",
	)
}

// Test_Device_Delete_RefusesTopologyDevice verifies that Delete refuses to
// remove a predefined topology device and leaves the registry unchanged.
func Test_Device_Delete_RefusesTopologyDevice(t *testing.T) {
	harness := newDeviceHarness(t)

	svc := newDeviceService(t, harness)

	_, err := svc.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "d0"})

	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, deviceNames(t, harness), "d0")
}

// Test_Device_Delete_RefusesOverlongName verifies that Delete refuses a
// name a device cannot hold whole as an invalid argument, even one that
// opens with a topology device's name, and leaves the registry unchanged.
func Test_Device_Delete_RefusesOverlongName(t *testing.T) {
	harness := newDeviceHarness(t)

	svc := newDeviceService(t, harness)

	_, err := svc.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "d0" + strings.Repeat("x", 128)})

	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Contains(t, deviceNames(t, harness), "d0")
}

// Test_Device_Delete_MissingDevice verifies that Delete reports NotFound
// for a device name absent from the registry.
func Test_Device_Delete_MissingDevice(t *testing.T) {
	harness := newDeviceHarness(t)

	svc := newDeviceService(t, harness)

	_, err := svc.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "absent"})

	require.Equal(t, codes.NotFound, status.Code(err))
}

// plainOwner adapts the plain service to the Device service's owner
// contract, standing in for the module wrapper the director wires.
type plainOwner struct {
	service *plain.DevicePlainService
}

func (m *plainOwner) DeviceType() string {
	return "plain"
}

func (m *plainOwner) Dataplane() (string, uint32) {
	return deviceOwnerPath, 0
}

func (m *plainOwner) DeleteDevice(name string) error {
	return m.service.DeleteDevice(name)
}

// recordingOwner records the deletes routed to an owner of one device
// type and answers them with a fixed error.
type recordingOwner struct {
	deviceType string
	memoryPath string
	instanceID uint32
	deleted    []string
	err        error
}

func (m *recordingOwner) DeviceType() string {
	return m.deviceType
}

func (m *recordingOwner) Dataplane() (string, uint32) {
	return m.memoryPath, m.instanceID
}

func (m *recordingOwner) DeleteDevice(name string) error {
	m.deleted = append(m.deleted, name)
	return m.err
}

// deviceOwnerPath is the shared-memory path the tests register owners
// for; it needs no existing file, only agreement between the Device
// service and its owners.
const deviceOwnerPath = "/dev/hugepages/yanet"

// newPlainOwnerHarness attaches a plain agent and publishes the named
// device through a real plain service.
func newPlainOwnerHarness(t *testing.T, name string) (*dataplaneut.Harness, *plain.DevicePlainService) {
	t.Helper()

	harness := newDeviceHarness(t)
	shm := harness.SharedMemory()

	agent, err := shm.AgentAttach("plain", 0, datasize.MB*4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	service := plain.NewDevicePlainService(plain.NewBackend(harness.NativeAgent(t, agent), cpconfig.WithDelivery(harness.NativeDelivery(t))))
	_, err = service.UpdateDevice(
		t.Context(),
		&plainpb.UpdateDevicePlainRequest{Name: name, Device: &commonpb.Device{}},
	)
	require.NoError(t, err)

	return harness, service
}

// Test_Device_Delete_ReclaimsOwnerEntry verifies that a delete routed to
// the owner of the device's type removes the registry entry together with
// the owner's published entry, so the handle does not wait for a later
// update under the same name.
func Test_Device_Delete_ReclaimsOwnerEntry(t *testing.T) {
	harness, service := newPlainOwnerHarness(t, "extra")
	require.Contains(t, deviceNames(t, harness), "extra")

	svc := newDeviceService(t, harness, &plainOwner{service: service})

	_, err := svc.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	require.NotContains(t, deviceNames(t, harness), "extra")
	err = service.DeleteDevice("extra")
	require.ErrorIs(t, err, configstore.ErrNotFound)
}

// Test_Device_Delete_RemovesDevicePublishedBesideOwner verifies that a
// device published beside its owner — before a restart or through another
// writer — is still removed from the registry when the owner knows nothing
// of the name.
func Test_Device_Delete_RemovesDevicePublishedBesideOwner(t *testing.T) {
	harness := newDeviceHarness(t)
	shm := harness.SharedMemory()

	agent, err := shm.AgentAttach("plain", 0, datasize.MB*4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{Name: "extra"})

	svc := newDeviceService(t, harness, &plainOwner{service: plain.NewDevicePlainService(plain.NewBackend(harness.NativeAgent(t, agent), cpconfig.WithDelivery(harness.NativeDelivery(t))))})

	_, err = svc.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	require.NotContains(t, deviceNames(t, harness), "extra")
}

// Test_Device_Delete_IgnoresOwnerOfOtherType verifies that only the owner
// of the deleted device's type is asked to reclaim the name.
func Test_Device_Delete_IgnoresOwnerOfOtherType(t *testing.T) {
	harness := newDeviceHarness(t)
	shm := harness.SharedMemory()

	agent, err := shm.AgentAttach("plain", 0, datasize.MB*4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{Name: "extra"})

	other := &recordingOwner{deviceType: "vlan", memoryPath: deviceOwnerPath}
	svc := newDeviceService(t, harness, other)

	_, err = svc.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	require.Empty(t, other.deleted)
	require.NotContains(t, deviceNames(t, harness), "extra")
}

// Test_Device_Delete_ReportsOwnerRefusal verifies that a delete the owner
// refuses reaches the caller with the refusing status and leaves the
// device in the registry.
func Test_Device_Delete_ReportsOwnerRefusal(t *testing.T) {
	harness := newDeviceHarness(t)

	owner := &recordingOwner{
		deviceType: "plain",
		memoryPath: deviceOwnerPath,
		err:        ffi.ErrFailedPrecondition,
	}
	svc := newDeviceService(t, harness, owner)

	_, err := svc.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "d0"})

	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, []string{"d0"}, owner.deleted)
	require.Contains(t, deviceNames(t, harness), "d0")
}

// Test_Device_Delete_IgnoresOwnerOfOtherDataplane verifies that an owner
// serving another shared-memory dataplane is not routed this service's
// deletes: the device is removed from this dataplane's registry alone.
func Test_Device_Delete_IgnoresOwnerOfOtherDataplane(t *testing.T) {
	harness := newDeviceHarness(t)
	shm := harness.SharedMemory()

	agent, err := shm.AgentAttach("plain", 0, datasize.MB*4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{Name: "extra"})

	foreign := &recordingOwner{
		deviceType: "plain",
		memoryPath: "/dev/hugepages/other",
	}
	svc := newDeviceService(t, harness, foreign)

	_, err = svc.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	require.Empty(t, foreign.deleted)
	require.NotContains(t, deviceNames(t, harness), "extra")
}

// Test_Device_Delete_IgnoresOwnerOfOtherInstance verifies that an owner
// serving another instance of the same shared-memory dataplane is not
// routed this service's deletes either.
func Test_Device_Delete_IgnoresOwnerOfOtherInstance(t *testing.T) {
	harness := newDeviceHarness(t)
	shm := harness.SharedMemory()

	agent, err := shm.AgentAttach("plain", 0, datasize.MB*4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{Name: "extra"})

	foreign := &recordingOwner{
		deviceType: "plain",
		memoryPath: deviceOwnerPath,
		instanceID: 1,
	}
	svc := newDeviceService(t, harness, foreign)

	_, err = svc.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	require.Empty(t, foreign.deleted)
	require.NotContains(t, deviceNames(t, harness), "extra")
}
