package fwstate_test

import (
	"net/netip"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	fwstate "github.com/yanet-platform/yanet2/modules/fwstate/controlplane"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatepb/v1"
)

// Test_Backend_NewConfig_WritesSyncSettings verifies that a config built
// from requested sync settings holds their timeouts, suppression window and
// MTU, and their endpoints and listeners with each port in network byte
// order.
func Test_Backend_NewConfig_WritesSyncSettings(t *testing.T) {
	_, owner := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-backend")
	backend := fwstate.NewBackend(owner)
	address := func(text string) *commonpb.IPv6Address {
		return commonpb.NewIPv6Address(netip.MustParseAddr(text).As16())
	}
	syncConfig := &fwstatepb.SyncConfig{
		Endpoints: []*fwstatepb.SyncEndpoint{
			{SrcAddr: address("2001:db8::1"), DstAddr: address("ff02::1"), Port: proto.Uint32(4789)},
			{SrcAddr: address("2001:db8::1"), DstAddr: address("2001:db8::2"), Port: proto.Uint32(4790)},
		},
		Listeners: []*fwstatepb.SyncListenEndpoint{
			{DstAddr: address("ff02::1"), Port: proto.Uint32(4791)},
			{DstAddr: address("2001:db8::3"), Port: proto.Uint32(4792)},
		},
		TcpSynAck: proto.Uint64(11), TcpSyn: proto.Uint64(12),
		TcpFin: proto.Uint64(13), Tcp: proto.Uint64(14), Udp: proto.Uint64(15),
		Default: proto.Uint64(16), SyncSuppressTimeout: proto.Uint64(8e9),
		SyncMtu: proto.Uint32(9000),
	}

	config, err := backend.NewConfig("fw0", syncConfig, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, config.Free()) })

	settings := &(*layout.FwstateModuleConfig)(unsafe.Pointer(config.Module())).SyncConfig
	require.Equal(t, layout.FwstateTimeouts{
		TcpSynAck: 11, TcpSyn: 12, TcpFin: 13, Tcp: 14, Udp: 15, Default: 16,
	}, settings.Timeouts)
	require.Equal(t, uint64(8e9), settings.SyncSuppressTimeout)
	require.Equal(t, uint16(9000), settings.SyncMtu)

	endpoints := unsafe.Slice(settings.Endpoints.Get(), settings.EndpointCount)
	require.Len(t, endpoints, len(syncConfig.GetEndpoints()))
	for idx, want := range syncConfig.GetEndpoints() {
		require.Equal(t, want.GetSrcAddr().ToAddr().As16(), endpoints[idx].SrcAddr, "endpoint %d's source", idx)
		require.Equal(t, want.GetDstAddr().ToAddr().As16(), endpoints[idx].DstAddr, "endpoint %d's destination", idx)
		port := (*[2]byte)(unsafe.Pointer(&endpoints[idx].Port))
		require.Equal(t, [2]byte{byte(want.GetPort() >> 8), byte(want.GetPort())}, *port, "endpoint %d's port", idx)
	}
	listeners := unsafe.Slice(settings.Listeners.Get(), settings.ListenerCount)
	require.Len(t, listeners, len(syncConfig.GetListeners()))
	for idx, want := range syncConfig.GetListeners() {
		require.Equal(t, want.GetDstAddr().ToAddr().As16(), listeners[idx].DstAddr, "listener %d's destination", idx)
		port := (*[2]byte)(unsafe.Pointer(&listeners[idx].Port))
		require.Equal(t, [2]byte{byte(want.GetPort() >> 8), byte(want.GetPort())}, *port, "listener %d's port", idx)
	}
}
