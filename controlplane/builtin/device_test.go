package builtin_test

import (
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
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

// newDeviceHarness starts a one-worker dataplane with a predefined plain
// device and owns its storage until the test ends.
func newDeviceHarness(t *testing.T) *nativetest.Dataplane {
	t.Helper()
	return nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		Devices:     []string{"d0"},
		DeviceTypes: []string{"plain"},
	})
}

// attachDeviceAgent attaches a plain agent in the fixture's storage.
func attachDeviceAgent(t *testing.T, harness *nativetest.Dataplane) *agent.Agent {
	t.Helper()
	owner, err := agent.Attach(harness.Instance(), "plain", uint64(datasize.MB*4))
	require.NoError(t, err)
	return owner
}

// publishPlainDevice publishes a plain device directly into the registry.
//
// Its allocation remains in the fixture's storage until teardown.
func publishPlainDevice(t *testing.T, harness *nativetest.Dataplane, owner *agent.Agent, name string) {
	t.Helper()
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{Name: name})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(
		harness.Instance(), []*layout.CpDevice{device}, cpconfig.WithDelivery(harness.Deliver),
	))
}

// deviceNames returns the names of the devices the harness's dataplane
// publishes now, in registry order.
func deviceNames(t *testing.T, harness *nativetest.Dataplane) []string {
	t.Helper()

	generation, err := harness.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()

	var names []string
	for _, device := range generation.Devices() {
		names = append(names, device.Name)
	}
	return names
}

// newDeviceService returns a Device service over the harness's dataplane
// with the owners, delivering what its own deletes publish.
func newDeviceService(t *testing.T, harness *nativetest.Dataplane, owners ...builtin.DeviceOwner) *builtin.Device {
	t.Helper()

	return builtin.NewDevice(
		harness.Instance(),
		deviceOwnerPath,
		owners,
		cpconfig.WithDelivery(harness.Deliver),
	)
}

// Test_Device_List_ReportsDevicesInRegistryOrder verifies that List
// reports every device the dataplane publishes with its type and registry
// index, the topology device first.
func Test_Device_List_ReportsDevicesInRegistryOrder(t *testing.T) {
	harness := newDeviceHarness(t)
	owner := attachDeviceAgent(t, harness)
	publishPlainDevice(t, harness, owner, "extra")
	service := newDeviceService(t, harness)

	response, err := service.List(t.Context(), &ynpb.ListDevicesRequest{})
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
	owner := attachDeviceAgent(t, harness)

	publishPlainDevice(t, harness, owner, "extra")
	require.Contains(t, deviceNames(t, harness), "extra")

	service := newDeviceService(t, harness)

	_, err := service.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	names := deviceNames(t, harness)
	require.NotContains(t, names, "extra")
	require.Contains(t, names, "d0")
}

// Test_Device_Delete_RefusesTopologyDevice verifies that Delete refuses to
// remove a predefined topology device and leaves the registry unchanged.
func Test_Device_Delete_RefusesTopologyDevice(t *testing.T) {
	harness := newDeviceHarness(t)

	service := newDeviceService(t, harness)

	_, err := service.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "d0"})

	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, deviceNames(t, harness), "d0")
}

// Test_Device_Delete_RefusesOverlongName verifies that Delete refuses a
// name a device cannot hold whole as an invalid argument, even one that
// opens with a topology device's name, and leaves the registry unchanged.
func Test_Device_Delete_RefusesOverlongName(t *testing.T) {
	harness := newDeviceHarness(t)

	service := newDeviceService(t, harness)

	_, err := service.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "d0" + strings.Repeat("x", 128)})

	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Contains(t, deviceNames(t, harness), "d0")
}

// Test_Device_Delete_MissingDevice verifies that Delete reports NotFound
// for a device name absent from the registry.
func Test_Device_Delete_MissingDevice(t *testing.T) {
	harness := newDeviceHarness(t)

	service := newDeviceService(t, harness)

	_, err := service.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "absent"})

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
func newPlainOwnerHarness(t *testing.T, name string) (*nativetest.Dataplane, *plain.DevicePlainService) {
	t.Helper()

	harness := newDeviceHarness(t)
	owner := attachDeviceAgent(t, harness)

	service := plain.NewDevicePlainService(plain.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver)))
	_, err := service.UpdateDevice(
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
	harness, ownerService := newPlainOwnerHarness(t, "extra")
	require.Contains(t, deviceNames(t, harness), "extra")

	service := newDeviceService(t, harness, &plainOwner{service: ownerService})

	_, err := service.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	require.NotContains(t, deviceNames(t, harness), "extra")
	err = ownerService.DeleteDevice("extra")
	require.ErrorIs(t, err, configstore.ErrNotFound)
}

// Test_Device_Delete_RemovesDevicePublishedBesideOwner verifies that a
// device published beside its owner — before a restart or through another
// writer — is still removed from the registry when the owner knows nothing
// of the name.
func Test_Device_Delete_RemovesDevicePublishedBesideOwner(t *testing.T) {
	harness := newDeviceHarness(t)
	owner := attachDeviceAgent(t, harness)

	publishPlainDevice(t, harness, owner, "extra")

	service := newDeviceService(t, harness, &plainOwner{service: plain.NewDevicePlainService(plain.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver)))})

	_, err := service.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	require.NotContains(t, deviceNames(t, harness), "extra")
}

// Test_Device_Delete_IgnoresOwnerOfOtherType verifies that only the owner
// of the deleted device's type is asked to reclaim the name.
func Test_Device_Delete_IgnoresOwnerOfOtherType(t *testing.T) {
	harness := newDeviceHarness(t)
	owner := attachDeviceAgent(t, harness)

	publishPlainDevice(t, harness, owner, "extra")

	other := &recordingOwner{deviceType: "vlan", memoryPath: deviceOwnerPath}
	service := newDeviceService(t, harness, other)

	_, err := service.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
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
		err:        cerrors.FailedPrecondition,
	}
	service := newDeviceService(t, harness, owner)

	_, err := service.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "d0"})

	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, []string{"d0"}, owner.deleted)
	require.Contains(t, deviceNames(t, harness), "d0")
}

// Test_Device_Delete_IgnoresOwnerOfOtherDataplane verifies that an owner
// serving another shared-memory dataplane is not routed this service's
// deletes: the device is removed from this dataplane's registry alone.
func Test_Device_Delete_IgnoresOwnerOfOtherDataplane(t *testing.T) {
	harness := newDeviceHarness(t)
	owner := attachDeviceAgent(t, harness)

	publishPlainDevice(t, harness, owner, "extra")

	foreign := &recordingOwner{
		deviceType: "plain",
		memoryPath: "/dev/hugepages/other",
	}
	service := newDeviceService(t, harness, foreign)

	_, err := service.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	require.Empty(t, foreign.deleted)
	require.NotContains(t, deviceNames(t, harness), "extra")
}

// Test_Device_Delete_IgnoresOwnerOfOtherInstance verifies that an owner
// serving another instance of the same shared-memory dataplane is not
// routed this service's deletes either.
func Test_Device_Delete_IgnoresOwnerOfOtherInstance(t *testing.T) {
	harness := newDeviceHarness(t)
	owner := attachDeviceAgent(t, harness)

	publishPlainDevice(t, harness, owner, "extra")

	foreign := &recordingOwner{
		deviceType: "plain",
		memoryPath: deviceOwnerPath,
		instanceID: 1,
	}
	service := newDeviceService(t, harness, foreign)

	_, err := service.Delete(t.Context(), &ynpb.DeleteDeviceRequest{Name: "extra"})
	require.NoError(t, err)

	require.Empty(t, foreign.deleted)
	require.NotContains(t, deviceNames(t, harness), "extra")
}
