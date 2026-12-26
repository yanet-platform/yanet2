package builtin_test

import (
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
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

// newDeviceClient connects through validation to a device registry backed
// by the harness and the given owners.
func newDeviceClient(
	t *testing.T,
	harness *nativetest.Dataplane,
	owners ...builtin.DeviceOwner,
) *ynfb.DeviceServiceClient {
	t.Helper()

	service := builtin.NewDevice(
		harness.Instance(),
		deviceOwnerPath,
		owners,
		cpconfig.WithDelivery(harness.Deliver),
	)
	return ynfb.NewDeviceServiceClient(builtinConnection(t, service.RegisterService))
}

// deleteDeviceRequest addresses a single device by its exact name.
func deleteDeviceRequest(name string) *xgrpc.FlatBuffer[ynfb.DeleteDeviceRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&ynfb.DeleteDeviceRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.DeleteDeviceRequest](builder)
}

// Test_Device_List_ReportsDevicesInRegistryOrder verifies that deletion
// leaves a gap in the indices and preserves the remaining names exactly.
func Test_Device_List_ReportsDevicesInRegistryOrder(t *testing.T) {
	harness := newDeviceHarness(t)
	owner := attachDeviceAgent(t, harness)
	publishPlainDevice(t, harness, owner, "extra")
	publishPlainDevice(t, harness, owner, "\ufeffextra")
	client := newDeviceClient(t, harness)
	_, err := client.Delete(t.Context(), deleteDeviceRequest("extra"))
	require.NoError(t, err)

	response, err := requireReadReleasesPin(t, harness, func() (*ynfb.ListDevicesResponse, error) {
		return client.List(t.Context(), ynfb.NewListDevicesRequest())
	})
	require.NoError(t, err)
	require.Equal(t, []*ynfb.DeviceIdT{
		{Type: "plain", Name: "d0", Index: 0},
		{Type: "plain", Name: "\ufeffextra", Index: 2},
	}, response.UnPack().Ids)
}

// Test_Device_Delete_RemovesDevice verifies that Delete removes a
// non-topology device from the dataplane registry while leaving the
// predefined topology device in place.
func Test_Device_Delete_RemovesDevice(t *testing.T) {
	harness := newDeviceHarness(t)
	owner := attachDeviceAgent(t, harness)

	publishPlainDevice(t, harness, owner, "extra")
	require.Contains(t, deviceNames(t, harness), "extra")

	client := newDeviceClient(t, harness)

	_, err := client.Delete(t.Context(), deleteDeviceRequest("extra"))
	require.NoError(t, err)

	names := deviceNames(t, harness)
	require.NotContains(t, names, "extra")
	require.Contains(t, names, "d0")
}

// Test_Device_Delete_RefusesTopologyDevice verifies that Delete refuses to
// remove a predefined topology device and leaves the registry unchanged.
func Test_Device_Delete_RefusesTopologyDevice(t *testing.T) {
	harness := newDeviceHarness(t)

	client := newDeviceClient(t, harness)

	_, err := client.Delete(t.Context(), deleteDeviceRequest("d0"))

	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, deviceNames(t, harness), "d0")
}

// Test_Device_Delete_RejectsInvalidNames verifies that invalid input never
// reaches the owner or removes a matching prefix from the registry.
func Test_Device_Delete_RejectsInvalidNames(t *testing.T) {
	harness := newDeviceHarness(t)
	owner := &recordingOwner{deviceType: "plain", memoryPath: deviceOwnerPath}
	client := newDeviceClient(t, harness, owner)
	require.Equal(t, len(layout.CpDevice{}.Name), commonfb.MaxDeviceNameLen)
	for _, name := range []string{"", "d0\x00backup", "d0" + strings.Repeat("x", 128)} {
		_, err := client.Delete(t.Context(), deleteDeviceRequest(name))
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	require.Empty(t, owner.deleted)
	require.Equal(t, []string{"d0"}, deviceNames(t, harness))
}

// Test_Device_Delete_MissingDevice verifies that Delete reports NotFound
// for a device name absent from the registry.
func Test_Device_Delete_MissingDevice(t *testing.T) {
	harness := newDeviceHarness(t)

	client := newDeviceClient(t, harness)

	_, err := client.Delete(t.Context(), deleteDeviceRequest("absent"))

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

	client := newDeviceClient(t, harness, &plainOwner{service: ownerService})

	_, err := client.Delete(t.Context(), deleteDeviceRequest("extra"))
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

	backend := plain.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver))
	client := newDeviceClient(t, harness, &plainOwner{service: plain.NewDevicePlainService(backend)})

	_, err := client.Delete(t.Context(), deleteDeviceRequest("extra"))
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
	client := newDeviceClient(t, harness, other)

	_, err := client.Delete(t.Context(), deleteDeviceRequest("extra"))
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
		err:        cpconfig.ErrTopologyDevice,
	}
	client := newDeviceClient(t, harness, owner)

	_, err := client.Delete(t.Context(), deleteDeviceRequest("d0"))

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
	client := newDeviceClient(t, harness, foreign)

	_, err := client.Delete(t.Context(), deleteDeviceRequest("extra"))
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
	client := newDeviceClient(t, harness, foreign)

	_, err := client.Delete(t.Context(), deleteDeviceRequest("extra"))
	require.NoError(t, err)

	require.Empty(t, foreign.deleted)
	require.NotContains(t, deviceNames(t, harness), "extra")
}
