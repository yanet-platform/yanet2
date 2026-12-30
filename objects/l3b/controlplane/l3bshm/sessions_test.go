//go:build linux && (amd64 || arm64)

package l3bshm_test

import (
	"net/netip"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_VirtualService_ReadSessionsPaging verifies that physical cursors skip
// expired and invalid records, cross layers, and return owned IPv4/IPv6 values.
func Test_VirtualService_ReadSessionsPaging(t *testing.T) {
	owner, _ := serviceOwner(t)
	start, err := l3bshm.WorkerMillis(owner.Instance)
	require.NoError(t, err)
	deadline := start + 60_000
	table, err := l3bshm.NewSessionTable(owner, "svc", 2, 16, 4)
	require.NoError(t, err)
	service, err := l3bshm.NewVirtualService(owner, "svc", completeService(), table)
	require.NoError(t, err)
	object := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
	older := object.Table.Head.Get()
	config := statemap.Config{KeySize: uint16(unsafe.Sizeof(layout.L3sKey{})), ValueSize: uint16(unsafe.Sizeof(layout.L3sValue{})), WorkerCount: 2, IndexSize: 16, ExtraBucketCount: 4, HashSeed: 1}
	require.NoError(t, statemap.InsertLayer(&object.Table, &object.CpObject.Entity.MemoryContext, config))
	newer := object.Table.Head.Get()
	for _, layer := range []*layout.Fwmap{newer, older} {
		for idx := range uint32(4) {
			*(*layout.L3sKey)(statemap.Key(layer, idx)) = layout.L3sKey{Family: 4, Transport: 17, PortsPresent: 1, SrcPort: uint16(1000 + idx), SrcAddr: [16]byte{10, 0, 0, byte(idx + 1)}, DstAddr: [16]byte{192, 0, 2, 100}}
			*(*layout.L3sValue)(statemap.Value(layer, idx)) = layout.L3sValue{Sequence: 2, Family: 4, PortPresent: 1, Incarnation: [32]byte{42}, ExpiresAt: deadline, Destination: [16]byte{192, 0, 2, 1}}
		}
		layer.KeyCursor = 4
	}
	(*layout.L3sValue)(statemap.Value(newer, 0)).ExpiresAt = start
	(*layout.L3sValue)(statemap.Value(newer, 1)).Family = 0
	(*layout.L3sKey)(statemap.Key(newer, 2)).Family = 0
	older.KeyCursor = 1
	*(*layout.L3sKey)(statemap.Key(older, 0)) = layout.L3sKey{Family: 6, Transport: 6, SrcAddr: netip.MustParseAddr("2001:db8::1").As16(), DstAddr: netip.MustParseAddr("2001:db8::2").As16()}
	*(*layout.L3sValue)(statemap.Value(older, 0)) = layout.L3sValue{Sequence: 2, Family: 6, ExpiresAt: deadline + 1, Destination: netip.MustParseAddr("2001:db8:2::1").As16()}
	first, cursor, now, err := service.ReadSessions(owner.Instance, 0, 0)
	require.NoError(t, err)
	require.GreaterOrEqual(t, now, start)
	require.EqualValues(t, 4, cursor)
	require.Equal(t, []l3bshm.Session{{Transport: 17, PortsPresent: true, VIPAddress: netip.MustParseAddr("192.0.2.100"), SourceAddress: netip.MustParseAddr("10.0.0.4"), SourcePort: 1003, RealAddress: netip.MustParseAddr("192.0.2.1"), RealPortPresent: true, RealIncarnation: [32]byte{42}, ExpiresAt: deadline}}, first)
	second, next, _, err := service.ReadSessions(owner.Instance, cursor, 2)
	require.NoError(t, err)
	require.Zero(t, next)
	require.Equal(t, []l3bshm.Session{{Transport: 6, VIPAddress: netip.MustParseAddr("2001:db8::2"), SourceAddress: netip.MustParseAddr("2001:db8::1"), RealAddress: netip.MustParseAddr("2001:db8:2::1"), ExpiresAt: deadline + 1}}, second)
	(*layout.L3sKey)(statemap.Key(newer, 3)).SrcAddr = [16]byte{}
	require.Equal(t, netip.MustParseAddr("10.0.0.4"), first[0].SourceAddress)
	for _, cursor := range []uint64{^uint64(0), uint64(9) << 32, uint64(1)<<32 | 100} {
		page, next, _, err := service.ReadSessions(owner.Instance, cursor, 2)
		require.NoError(t, err)
		require.Empty(t, page)
		require.Zero(t, next)
	}
	require.NoError(t, service.Free())
	require.NoError(t, table.Free())
}
