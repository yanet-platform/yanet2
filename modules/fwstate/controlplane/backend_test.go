package fwstate_test

import (
	"net/netip"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	fwstate "github.com/yanet-platform/yanet2/modules/fwstate/controlplane"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
)

// Test_Backend_Update_WritesSyncSettings verifies that a config built
// from requested sync settings holds their timeouts, suppression window and
// MTU, and their endpoints and listeners with each port in network byte
// order.
func Test_Backend_Update_WritesSyncSettings(t *testing.T) {
	harness, owner := newDeleteTestHarness(t, []string{"fwstate", "fwstate_receive"}, "fwstate-backend")
	backend := fwstate.NewBackend(owner, harness.deliver())
	address := func(text string) *commonfb.IPv6AddressT {
		return commonfb.NewIPv6Address(netip.MustParseAddr(text).As16())
	}
	syncConfig := &fwstatefb.SyncConfigT{
		Endpoints: []*fwstatefb.SyncEndpointT{
			{SrcAddr: address("2001:db8::1"), DstAddr: address("ff02::1"), Port: 4789},
			{SrcAddr: address("2001:db8::1"), DstAddr: address("2001:db8::2"), Port: 4790},
		},
		Listeners: []*fwstatefb.SyncListenEndpointT{
			{DstAddr: address("ff02::1"), Port: 4791},
			{DstAddr: address("2001:db8::3"), Port: 4792},
		},
		TcpSynAck: new(uint64(11)), TcpSyn: new(uint64(12)),
		TcpFin: new(uint64(13)), Tcp: new(uint64(14)), Udp: new(uint64(15)),
		Default: new(uint64(16)), SyncSuppressTimeout: new(uint64(8e9)),
		SyncMtu: new(uint32(9000)),
	}

	receiverConfig := *syncConfig
	receiverConfig.Endpoints = nil
	syncConfig.Listeners = nil
	receiver := backend.Receiver()
	receiverRequest := updateRequest("fw0", nil, nil, &receiverConfig)
	receiverHandle, err := receiver.Update("fw0", receiverRequest.Merge(nil))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, receiver.Delete("fw0")); require.NoError(t, receiverHandle.Free()) })
	request := updateRequest("fw0", nil, nil, syncConfig)
	handle, err := backend.Update("fw0", request.Merge(nil))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, backend.Delete("fw0"))
		require.NoError(t, handle.Free())
	})
	generation, err := owner.Instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	module := generation.LookupModule("fwstate", "fw0")
	require.NotNil(t, module)
	settings := &(*layout.FwstateModuleConfig)(unsafe.Pointer(module)).SyncConfig
	require.Equal(t, layout.FwstateTimeouts{
		TcpSynAck: 11, TcpSyn: 12, TcpFin: 13, Tcp: 14, Udp: 15, Default: 16,
	}, settings.Timeouts)
	require.Equal(t, uint64(8e9), settings.SyncSuppressTimeout)
	require.Equal(t, uint16(9000), settings.SyncMtu)

	endpoints := unsafe.Slice(settings.Endpoints.Get(), settings.EndpointCount)
	require.Len(t, endpoints, len(syncConfig.Endpoints))
	for idx, want := range syncConfig.Endpoints {
		require.Equal(t, want.SrcAddr, commonfb.NewIPv6Address(endpoints[idx].SrcAddr), "endpoint %d's source", idx)
		require.Equal(t, want.DstAddr, commonfb.NewIPv6Address(endpoints[idx].DstAddr), "endpoint %d's destination", idx)
		port := (*[2]byte)(unsafe.Pointer(&endpoints[idx].Port))
		require.Equal(t, [2]byte{byte(want.Port >> 8), byte(want.Port)}, *port, "endpoint %d's port", idx)
	}
	receiverModule := generation.LookupModule("fwstate-receive", "fw0")
	require.NotNil(t, receiverModule)
	receiverNative := (*layout.FwstateModuleConfig)(unsafe.Pointer(receiverModule))
	require.True(t, receiverNative.Positions.IsNil())
	settings = &receiverNative.SyncConfig
	listeners := unsafe.Slice(settings.Listeners.Get(), settings.ListenerCount)
	require.Len(t, listeners, len(receiverConfig.Listeners))
	for idx, want := range receiverConfig.Listeners {
		require.Equal(t, want.DstAddr, commonfb.NewIPv6Address(listeners[idx].DstAddr), "listener %d's destination", idx)
		port := (*[2]byte)(unsafe.Pointer(&listeners[idx].Port))
		require.Equal(t, [2]byte{byte(want.Port >> 8), byte(want.Port)}, *port, "listener %d's port", idx)
	}
}
