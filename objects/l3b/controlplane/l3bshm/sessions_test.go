//go:build linux && (amd64 || arm64)

package l3bshm_test

import (
	"net/netip"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_VirtualService_ReadSessionsPaging verifies that physical cursors skip
// expired and invalid records, cross layers, and return owned IPv4/IPv6 values.
func Test_VirtualService_ReadSessionsPaging(t *testing.T) {
	owner, dataplane := serviceOwner(t)
	require.NoError(t, dataplane.SetTime(time.Unix(0, 100)))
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
			*(*layout.L3sKey)(statemap.Key(layer, idx)) = layout.L3sKey{Family: 4, SrcPort: uint16(1000 + idx), SrcAddr: [16]byte{10, 0, 0, byte(idx + 1)}}
			*(*layout.L3sValue)(statemap.Value(layer, idx)) = layout.L3sValue{Family: 4, ExpiresAt: 200, Destination: [16]byte{192, 0, 2, 1}}
		}
		layer.KeyCursor = 4
	}
	(*layout.L3sValue)(statemap.Value(newer, 0)).ExpiresAt = 100
	(*layout.L3sValue)(statemap.Value(newer, 1)).Family = 0
	(*layout.L3sKey)(statemap.Key(newer, 2)).Family = 0
	older.KeyCursor = 1
	*(*layout.L3sKey)(statemap.Key(older, 0)) = layout.L3sKey{Family: 6, SrcPort: 4321, SrcAddr: netip.MustParseAddr("2001:db8::1").As16()}
	*(*layout.L3sValue)(statemap.Value(older, 0)) = layout.L3sValue{Family: 6, ExpiresAt: 300, Destination: netip.MustParseAddr("2001:db8:2::1").As16()}
	first, cursor, now, err := service.ReadSessions(owner.Instance, 0, 0)
	require.NoError(t, err)
	require.EqualValues(t, 100, now)
	require.EqualValues(t, 4, cursor)
	require.Equal(t, []l3bshm.Session{{SourceAddress: netip.MustParseAddr("10.0.0.4"), SourcePort: 1003, RealAddress: netip.MustParseAddr("192.0.2.1"), ExpiresAt: 200}}, first)
	second, next, _, err := service.ReadSessions(owner.Instance, cursor, 2)
	require.NoError(t, err)
	require.Zero(t, next)
	require.Equal(t, []l3bshm.Session{{SourceAddress: netip.MustParseAddr("2001:db8::1"), SourcePort: 4321, RealAddress: netip.MustParseAddr("2001:db8:2::1"), ExpiresAt: 300}}, second)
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
