//go:build linux && (amd64 || arm64)

package l3bshm_test

import (
	"net/netip"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// serviceOwner attaches a native owner to a helper with both L3B object types.
func serviceOwner(t *testing.T) (*agent.Agent, *nativetest.Dataplane) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Workers: 2, CPMemory: uint64(128 * datasize.MB), Modules: []string{"l3b"}, ObjectTypes: []string{"l3b_session_table", "l3b_virtual_service"}})
	owner, err := agent.Attach(dataplane.Instance(), "l3b", uint64(32*datasize.MB))
	require.NoError(t, err)
	return owner, dataplane
}

// completeService exercises both classifier families and tunnel layouts.
func completeService() l3bshm.VirtualServiceConfig {
	return l3bshm.VirtualServiceConfig{
		HashMask: 0xff, IndexMask: 0x7f, RingCapacity: 8,
		SchedulerFlags: 1, Flags: 3, DSCPFlags: 0xba,
		SourceFilterRules: []l3bshm.SourceFilterRule{{Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}}},
		RealServers: []l3bshm.RealServer{
			{Type: l3bshm.IPv4, DestinationAddress: netip.MustParseAddr("192.0.2.1"), SourceNet: xnetip.MustParseNetwork("198.51.100.0/24")},
			{Type: l3bshm.IPv6, DestinationAddress: netip.MustParseAddr("2001:db8::1"), SourceNet: xnetip.MustParseNetwork("2001:db8:2::/64")},
		},
	}
}

// Test_NewVirtualService_EachAllocationFailure covers counters and both source
// classifiers; every failed prefix leaves the borrowed table and arena intact.
func Test_NewVirtualService_EachAllocationFailure(t *testing.T) {
	owner, _ := serviceOwner(t)
	table, err := l3bshm.NewSessionTable(owner, "svc", 2, 16, 4)
	require.NoError(t, err)
	before := snapshotOwner(owner)
	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		expected := snapshotOwner(owner)
		service, err := l3bshm.NewVirtualService(owner, "svc", completeService(), table)
		if err != nil {
			require.Nil(t, service)
		} else {
			require.NoError(t, service.Free())
		}
		require.Equal(t, expected, snapshotOwner(owner))
		return err
	})
	require.Equal(t, before, snapshotOwner(owner))
	require.NoError(t, table.Free())
}

// Test_VirtualService_LayoutRuntimeAndBorrowedTable verifies that runtime
// changes preserve the borrowed table and every tunnel field matches C layout.
func Test_VirtualService_LayoutRuntimeAndBorrowedTable(t *testing.T) {
	owner, _ := serviceOwner(t)
	before := snapshotOwner(owner)
	table, err := l3bshm.NewSessionTable(owner, "svc", 2, 16, 4)
	require.NoError(t, err)
	config := completeService()
	config.SessionTimeouts.TCPSyn = 9
	service, err := l3bshm.NewVirtualService(owner, "svc", config, table)
	require.NoError(t, err)
	value := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).VirtualService
	require.Equal(t, uint32(9), value.SessionTimeouts.TcpSyn)
	require.Equal(t, uint32(60), value.SessionTimeouts.Tcp)
	require.Equal(t, uint32(60), value.SessionTimeouts.Udp)
	require.Equal(t, config.HashMask, value.SchedulerHashMask)
	require.Equal(t, config.IndexMask, value.SchedulerIndexMask)
	require.Equal(t, config.Flags, value.Flags)
	require.Equal(t, config.DSCPFlags, value.DscpFlags)
	reals := unsafe.Slice(value.RealServers.Get(), value.RealServerCount)
	require.Equal(t, config.RealServers[0].SourceNet.Addr().As4(), (*layout.Net4)(unsafe.Pointer(&reals[0].SourceNet)).Addr)
	require.Equal(t, config.RealServers[1].SourceNet.Mask().As16(), (*layout.Net6)(unsafe.Pointer(&reals[1].SourceNet)).Mask)
	require.Equal(t, config.RealServers[1].DestinationAddress.As16(), (*layout.Net6Addr)(unsafe.Pointer(&reals[1].DestinationAddr)).Bytes)
	for _, real := range reals {
		require.Zero(t, real.State)
	}
	require.NoError(t, service.UpdateRing([]uint32{1, 0, 1}))
	sequence := value.RealRing.Sequence
	require.Error(t, service.UpdateRing([]uint32{2}))
	require.Error(t, service.UpdateRing(make([]uint32, 9)))
	require.Equal(t, sequence, value.RealRing.Sequence)
	require.Equal(t, []uint32{1, 0, 1}, unsafe.Slice(value.RealRing.ServerIndexes.Get(), value.RealRing.Count))
	require.NoError(t, service.SetRealServerState(1, true))
	require.Equal(t, layout.RealState(layout.L3bRealEnabled), reals[1].State)
	require.Error(t, service.SetRealServerState(2, true))
	require.NoError(t, service.UpdateRing(nil))
	require.Zero(t, value.RealRing.Count)
	require.NoError(t, service.Free())
	require.NotNil(t, table.Object())
	require.NoError(t, service.Free())
	require.NoError(t, table.Free())
	require.Equal(t, before, snapshotOwner(owner))
}

// Test_VirtualService_FreePinnedGeneration verifies that both objects remain
// allocated until the retired generation's last reader releases its reference.
func Test_VirtualService_FreePinnedGeneration(t *testing.T) {
	owner, dataplane := serviceOwner(t)
	table, err := l3bshm.NewSessionTable(owner, "svc", 2, 16, 4)
	require.NoError(t, err)
	service, err := l3bshm.NewVirtualService(owner, "svc", completeService(), table)
	require.NoError(t, err)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	require.NoError(t, cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{service.Object(), table.Object()}, options...))
	previous, err := owner.Instance.Pin()
	require.NoError(t, err)
	require.NoError(t, cpconfig.DeleteObject(owner.Instance, "l3b_virtual_service", "svc", options...))
	require.NoError(t, cpconfig.DeleteObject(owner.Instance, "l3b_session_table", "svc", options...))
	require.ErrorIs(t, service.Free(), cpconfig.ErrStillReferenced)
	require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced)
	previous.Release()
	require.NoError(t, service.Free())
	require.NoError(t, table.Free())
}

// Test_VirtualService_RingSequenceNeverWraps verifies that the final update
// succeeds once and an exhausted or odd sequence leaves every ring word intact.
func Test_VirtualService_RingSequenceNeverWraps(t *testing.T) {
	owner, _ := serviceOwner(t)
	table, err := l3bshm.NewSessionTable(owner, "svc", 2, 16, 4)
	require.NoError(t, err)
	service, err := l3bshm.NewVirtualService(owner, "svc", completeService(), table)
	require.NoError(t, err)
	ring := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).VirtualService.RealRing
	ring.Sequence = ^uint32(0) - 3
	require.NoError(t, service.UpdateRing([]uint32{1, 0}))
	require.Equal(t, ^uint32(0)-1, ring.Sequence)
	for _, sequence := range []uint32{^uint32(0) - 1, ^uint32(0), 1} {
		ring.Sequence = sequence
		before := append([]uint32{}, unsafe.Slice(ring.ServerIndexes.Get(), ring.Capacity)...)
		require.Error(t, service.UpdateRing([]uint32{0}))
		require.Equal(t, sequence, ring.Sequence)
		require.EqualValues(t, 2, ring.Count)
		require.Equal(t, before, unsafe.Slice(ring.ServerIndexes.Get(), ring.Capacity))
	}
	require.NoError(t, service.Free())
	require.NoError(t, table.Free())
}
