package operatorfb

import (
	"cmp"
	"fmt"
	"net"
	"net/netip"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
)

// A capacity hint for one IPv6 neighbour with shared device and source strings.
// The first MAC and the timestamp can each need one word of alignment padding.
const (
	word          = flatbuffers.SizeUOffsetT
	addressSize   = 3*word + net.IPv6len
	padding       = 2 * (flatbuffers.SizeUint64 - word)
	neighbourSize = word + addressSize + 4*word + 3*flatbuffers.SizeUint64 + 2*flatbuffers.SizeUint32 + padding
)

// putNeighbours writes the live view directly into the message. A table
// read fills the source even for an unmerged cache.
func putNeighbours(builder *flatbuffers.Builder, view neigh.NexthopCacheView, table string) flatbuffers.UOffsetT {
	offsets := make([]flatbuffers.UOffsetT, 0, view.Len())
	for entry := range view.Entries() {
		nextHop := commonfb.PutIPAddress(builder, entry.NextHop)
		route := entry.HardwareRoute
		device := builder.CreateSharedString(route.Device)
		var source flatbuffers.UOffsetT
		if name := cmp.Or(entry.Source, table); name != "" {
			source = builder.CreateSharedString(name)
		}
		NeighbourEntryStart(builder)
		NeighbourEntryAddNextHop(builder, nextHop)
		NeighbourEntryAddLinkAddr(builder, commonfb.CreateMACAddress(builder, xnetip.MacAddrFrom6(route.DestinationMAC).Uint64()))
		NeighbourEntryAddHardwareAddr(builder, commonfb.CreateMACAddress(builder, xnetip.MacAddrFrom6(route.SourceMAC).Uint64()))
		NeighbourEntryAddState(builder, NeighbourState(entry.State))
		NeighbourEntryAddUpdatedAt(builder, entry.UpdatedAt.Unix())
		NeighbourEntryAddSource(builder, source)
		NeighbourEntryAddPriority(builder, entry.Priority)
		NeighbourEntryAddDevice(builder, device)
		offsets = append(offsets, NeighbourEntryEnd(builder))
	}
	return builder.CreateVectorOfTables(offsets)
}

// NewListNeighboursResponse preserves the winning source in the merged view.
func NewListNeighboursResponse(table string, view neigh.NexthopCacheView) *xgrpc.FlatBuffer[ListNeighboursResponse] {
	builder := flatbuffers.NewBuilder(view.Len() * neighbourSize)
	entries := putNeighbours(builder, view, table)
	ListNeighboursResponseStart(builder)
	ListNeighboursResponseAddNeighbours(builder, entries)
	builder.Finish(ListNeighboursResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ListNeighboursResponse](builder)
}

// NewSwapNeighboursRequest freezes one observation for all delivery attempts.
func NewSwapNeighboursRequest(table string, view neigh.NexthopCacheView) *xgrpc.FlatBuffer[SwapNeighboursRequest] {
	builder := flatbuffers.NewBuilder(view.Len()*neighbourSize + len(table))
	name := builder.CreateString(table)
	entries := putNeighbours(builder, view, "")
	SwapNeighboursRequestStart(builder)
	SwapNeighboursRequestAddTableName(builder, name)
	SwapNeighboursRequestAddEntries(builder, entries)
	builder.Finish(SwapNeighboursRequestEnd(builder))
	return xgrpc.TakeFlatBuffer[SwapNeighboursRequest](builder)
}

// decodeNeighbour copies the device name once per batch. Published entries must
// neither retain nor alias the incoming message.
func decodeNeighbour(wire *NeighbourEntry, devices map[string]string) (neigh.NeighbourEntry, error) {
	var nextHop commonfb.IPAddress
	address, err := wire.NextHop(&nextHop).ToAddr()
	if err != nil {
		return neigh.NeighbourEntry{}, fmt.Errorf("invalid next hop: %w", err)
	}
	device, ok := devices[string(wire.Device())]
	if !ok {
		device = string(wire.Device())
		devices[device] = device
	}
	var hardware, link commonfb.MACAddress
	return neigh.NeighbourEntry{
		NextHop: address,
		HardwareRoute: neigh.HardwareRoute{
			SourceMAC:      wire.HardwareAddr(&hardware).EUI48(),
			DestinationMAC: wire.LinkAddr(&link).EUI48(),
			Device:         device,
		},
		Priority: wire.Priority(),
	}, nil
}

// ToNeighbourEntries preserves the last observation of each next hop.
func (m *SwapNeighboursRequest) ToNeighbourEntries() (map[netip.Addr]neigh.NeighbourEntry, error) {
	entries := make(map[netip.Addr]neigh.NeighbourEntry, m.EntriesLength())
	devices := map[string]string{}
	var wire NeighbourEntry
	for idx := range m.EntriesLength() {
		m.Entries(&wire, idx)
		entry, err := decodeNeighbour(&wire, devices)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", idx, err)
		}
		entry.UpdatedAt = time.Unix(wire.UpdatedAt(), 0)
		entry.State = neigh.NeighbourState(wire.State())
		entries[entry.NextHop] = entry
	}
	return entries, nil
}

// ToNeighbourEntries installs permanent neighbours at the time of the update.
func (m *UpdateNeighboursRequest) ToNeighbourEntries() ([]neigh.NeighbourEntry, error) {
	entries := make([]neigh.NeighbourEntry, m.EntriesLength())
	devices := map[string]string{}
	var wire NeighbourEntry
	for idx := range entries {
		m.Entries(&wire, idx)
		entry, err := decodeNeighbour(&wire, devices)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", idx, err)
		}
		entry.UpdatedAt = time.Now()
		entry.State = neigh.NeighbourStatePermanent
		entries[idx] = entry
	}
	return entries, nil
}
