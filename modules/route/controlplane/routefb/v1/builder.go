package routefb

import (
	"net"
	"net/netip"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/hwroute"
)

// FIBBuilder encodes a full table in wire order and can be reused
// once the table is complete.
type FIBBuilder struct {
	builder                  *flatbuffers.Builder
	entries, hosts, nexthops []flatbuffers.UOffsetT
	shared                   map[countedRoute]flatbuffers.UOffsetT
}

type countedRoute struct {
	hwroute.HardwareRoute
	Counter string
}

// NewFIBBuilder uses the row counts as capacity hints only.
func NewFIBBuilder(entries, hosts int) *FIBBuilder {
	// Estimate one IPv6 range with a single shared nexthop or one host
	// with its own nexthop. Tables share their vtables after the first row.
	const (
		word    = flatbuffers.SizeUOffsetT
		address = 3*word + net.IPv6len // Table, vector length and address octets.
		entry   = word + 3*word + 3*word + 2*address + 2*word
		host    = word + 3*word + address + 2*word + 2*flatbuffers.SizeUint64
	)
	// Reserve at least one entry for the name and vectors of an empty dump.
	size := max(entry, entries*entry+hosts*host)
	return &FIBBuilder{
		builder: flatbuffers.NewBuilder(size),
		entries: make([]flatbuffers.UOffsetT, 0, entries),
		hosts:   make([]flatbuffers.UOffsetT, 0, hosts),
		shared:  map[countedRoute]flatbuffers.UOffsetT{},
	}
}

func (m *FIBBuilder) putNexthop(route hwroute.HardwareRoute, counter string) flatbuffers.UOffsetT {
	builder := m.builder
	device := builder.CreateSharedString(route.Device)
	var name flatbuffers.UOffsetT
	if counter != "" {
		name = builder.CreateSharedString(counter)
	}
	FIBNexthopStart(builder)
	FIBNexthopAddDstMac(builder, commonfb.CreateMACAddress(builder, xnetip.MacAddrFrom6(route.DestinationMAC).Uint64()))
	FIBNexthopAddSrcMac(builder, commonfb.CreateMACAddress(builder, xnetip.MacAddrFrom6(route.SourceMAC).Uint64()))
	FIBNexthopAddDevice(builder, device)
	FIBNexthopAddCounter(builder, name)
	return FIBNexthopEnd(builder)
}

// AddNexthop appends one member to the next range's ECMP list.
func (m *FIBBuilder) AddNexthop(route hwroute.HardwareRoute, counter string) {
	key := countedRoute{HardwareRoute: route, Counter: counter}
	offset, ok := m.shared[key]
	if !ok {
		offset = m.putNexthop(route, counter)
		m.shared[key] = offset
	}
	m.nexthops = append(m.nexthops, offset)
}

// AddEntry consumes the pending nexthops, including an empty list.
func (m *FIBBuilder) AddEntry(start, end netip.Addr) error {
	builder := m.builder
	bounds, err := commonfb.PutIPRange(builder, start, end)
	if err != nil {
		return err
	}
	nexthops := builder.CreateVectorOfTables(m.nexthops)
	m.nexthops = m.nexthops[:0]
	FIBEntryStart(builder)
	FIBEntryAddRange(builder, bounds)
	FIBEntryAddNexthops(builder, nexthops)
	m.entries = append(m.entries, FIBEntryEnd(builder))
	return nil
}

// AddHost writes a direct route without a dedicated counter.
func (m *FIBBuilder) AddHost(address netip.Addr, route hwroute.HardwareRoute) {
	builder := m.builder
	target := commonfb.PutIPAddress(builder, address)
	nexthop := m.putNexthop(route, "")
	FIBHostStart(builder)
	FIBHostAddAddress(builder, target)
	FIBHostAddNexthop(builder, nexthop)
	m.hosts = append(m.hosts, FIBHostEnd(builder))
}

func (m *FIBBuilder) finish(name string) {
	builder := m.builder
	module := builder.CreateString(name)
	entries := builder.CreateVectorOfTables(m.entries)
	hosts := builder.CreateVectorOfTables(m.hosts)
	UpdateFIBRequestStart(builder)
	UpdateFIBRequestAddModuleName(builder, module)
	UpdateFIBRequestAddEntries(builder, entries)
	UpdateFIBRequestAddHosts(builder, hosts)
	builder.Finish(UpdateFIBRequestEnd(builder))

	// All offsets belong to the buffer transferred to the caller.
	m.entries = m.entries[:0]
	m.hosts = m.hosts[:0]
	m.nexthops = m.nexthops[:0]
	clear(m.shared)
}

func (m *FIBBuilder) FinishUpdate(name string) *xgrpc.FlatBuffer[UpdateFIBRequest] {
	m.finish(name)
	return xgrpc.TakeFlatBuffer[UpdateFIBRequest](m.builder)
}

// FinishShow uses the update layout so a full dump can be replayed as is.
func (m *FIBBuilder) FinishShow(name string) *xgrpc.FlatBuffer[ShowFIBResponse] {
	m.finish(name)
	return xgrpc.TakeFlatBuffer[ShowFIBResponse](m.builder)
}
