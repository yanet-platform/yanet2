//go:build linux && (amd64 || arm64)

package l3bobjectshm_test

import (
	"net/netip"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm"
)

// serviceConfig returns both source families and two tunnel families.
func serviceConfig() l3bobjectshm.VirtualServiceConfig {
	return l3bobjectshm.VirtualServiceConfig{
		SourceFilterRules: []l3bobjectshm.SourceFilterRule{
			{
				Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
				PortRanges: filter.PortRanges{
					{From: 80, To: 81},
				},
			},
		},
		RealServers: []l3bobjectshm.RealServer{
			{Type: l3bobjectshm.IPv4, DestinationAddress: netip.MustParseAddr("172.16.0.10"), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")},
			{Type: l3bobjectshm.IPv6, DestinationAddress: netip.MustParseAddr("2001:db8::10"), SourceNet: xnetip.MustParseNetwork("2001:db8:1::/64")},
		},
		RingCapacity:   4,
		HashMask:       7,
		IndexMask:      3,
		SchedulerFlags: l3bobjectshm.SchedulerCounter,
		Flags:          l3bobjectshm.PureL3,
		DSCPFlags:      l3bobjectshm.DSCPFlagsOf(l3bobjectshm.DSCPMarkAlways, 12),
	}
}

// Test_VirtualService_CountersAndLiveUpdates verifies counter order, timeout
// defaults, disabled initial reals and validated atomic ring replacements.
func Test_VirtualService_CountersAndLiveUpdates(t *testing.T) {
	_, owner := newDataplane(t)
	table, err := l3bobjectshm.NewSessionTable(owner, "svc", 1, 64, 16)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, table.Free()) })
	config := serviceConfig()
	service, err := l3bobjectshm.NewVirtualService(owner, "svc", table, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Free()) })
	view := service.View()
	require.EqualValues(t, 7, view.SchedulerHashMask)
	require.EqualValues(t, 3, view.SchedulerIndexMask)
	require.Equal(t, config.Flags, view.Flags)
	require.Equal(t, config.DSCPFlags, view.DscpFlags)
	require.Equal(t, layout.L3bSessionTimeouts{Tcp: 60, TcpSyn: 60, TcpSynAck: 60, TcpFin: 60, Udp: 60, Other: 60}, view.SessionTimeouts)
	require.EqualValues(t, 0, cpconfig.LookupCounter(&service.Object().LinkCounterRegistry, "packets"))
	for idx, name := range []string{"incoming", "filter_rejected", "ring_empty", "real_disabled", "icmp_replied", "real/0", "real/1"} {
		require.EqualValues(t, idx, cpconfig.LookupCounter(&service.Object().CounterRegistry, name))
	}
	require.EqualValues(t, layout.CounterInvalid, cpconfig.LookupCounter(&service.Object().CounterRegistry, "missing"))
	require.Equal(t, []uint64{5, 6}, unsafe.Slice(view.RealCounterIds.Get(), 2))
	for _, real := range unsafe.Slice(view.RealServers.Get(), 2) {
		require.EqualValues(t, layout.L3bRealDisabled, real.State)
	}
	require.NoError(t, service.UpdateRing([]uint32{1, 0, 1}))
	require.EqualValues(t, 2, view.RealRing.Sequence)
	for _, indexes := range [][]uint32{{0, 1, 0, 1, 0}, {0, 2}} {
		require.ErrorIs(t, service.UpdateRing(indexes), l3bobjectshm.ErrInvalidService)
		require.Equal(t, []uint32{1, 0, 1}, unsafe.Slice(view.RealRing.ServerIndexes.Get(), 3))
		require.EqualValues(t, 2, view.RealRing.Sequence)
	}
	require.ErrorIs(t, service.SetRealServerState(2, true), l3bobjectshm.ErrInvalidService)
	require.NoError(t, service.SetRealServerState(0, true))
	require.EqualValues(t, layout.L3bRealEnabled, view.RealServers.Get().State)
	require.NoError(t, service.UpdateRing(nil))
	require.Zero(t, view.RealRing.Count)
	require.EqualValues(t, 4, view.RealRing.Sequence)
}

// Test_VirtualService_AllocationFailures verifies partial counters, reals and
// both classifiers unwind without freeing the borrowed session table.
func Test_VirtualService_AllocationFailures(t *testing.T) {
	_, owner := newDataplane(t)
	table, err := l3bobjectshm.NewSessionTable(owner, "svc", 1, 64, 16)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, table.Free()) })
	before := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		service, err := l3bobjectshm.NewVirtualService(owner, "svc", table, serviceConfig())
		if err != nil {
			require.Nil(t, service)
			return err
		}
		return service.Free()
	})
	require.Equal(t, before, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
}

// Test_VirtualService_ReleasedHandle verifies release is idempotent and later
// reads, writes and publication refuse the handle without dereferencing it.
func Test_VirtualService_ReleasedHandle(t *testing.T) {
	_, owner := newDataplane(t)
	table, err := l3bobjectshm.NewSessionTable(owner, "svc", 1, 64, 16)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, table.Free()) })
	service, err := l3bobjectshm.NewVirtualService(owner, "svc", table, serviceConfig())
	require.NoError(t, err)
	require.NoError(t, service.Free())
	require.NoError(t, service.Free())
	require.Nil(t, service.Object())
	require.Nil(t, service.View())
	require.ErrorIs(t, service.Publish(owner), l3bobjectshm.ErrReleased)
	require.ErrorIs(t, service.UpdateRing(nil), l3bobjectshm.ErrReleased)
	require.ErrorIs(t, service.SetRealServerState(0, true), l3bobjectshm.ErrReleased)
	_, _, _, err = service.ReadSessions(owner, 0, 100)
	require.ErrorIs(t, err, l3bobjectshm.ErrReleased)
	require.NoError(t, table.Free())
	require.Nil(t, table.Object())
	require.Nil(t, table.View())
	_, err = l3bobjectshm.NewVirtualService(owner, "svc", table, serviceConfig())
	require.ErrorIs(t, err, l3bobjectshm.ErrInvalidService)
}
