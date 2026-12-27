package route

import (
	"encoding/hex"
	"fmt"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routeshm"
)

// preparedFIB keeps just the distinct names and counters alongside the
// immutable request. The table build consumes each row once.
type preparedFIB struct {
	request  *routefb.UpdateFIBRequest
	Devices  []string
	names    map[string]string
	counters map[HardwareRoute]resolvedCounter
}

type resolvedCounter struct {
	Name      string
	Generated bool
}

func (m *preparedFIB) device(name []byte) string {
	if device, ok := m.names[string(name)]; ok {
		return device
	}
	device := string(name)
	m.names[device] = device
	m.Devices = append(m.Devices, device)
	return device
}

func (m *preparedFIB) route(nexthop *routefb.FIBNexthop) HardwareRoute {
	var source, destination commonfb.MACAddress
	return HardwareRoute{
		SourceMAC:      nexthop.SrcMac(&source).EUI48(),
		DestinationMAC: nexthop.DstMac(&destination).EUI48(),
		Device:         m.device(nexthop.Device()),
	}
}

// A hardware route has a single counter across all ranges. A generated
// name must agree with any explicit name for the same route.
func (m *preparedFIB) resolve(route HardwareRoute, name []byte) error {
	prior, found := m.counters[route]
	generated := len(name) == 0
	if found && (generated && prior.Generated || !generated && prior.Name == string(name)) {
		return nil
	}
	counter := string(name)
	if generated {
		counter = routefb.NexthopCounterPrefix + route.Device + "_" + hex.EncodeToString(route.DestinationMAC[:])
	}
	if found && prior.Name != counter {
		return fmt.Errorf("nexthop %s (device %q) carries conflicting counter names %q and %q", route, route.Device, prior.Name, counter)
	}
	m.counters[route] = resolvedCounter{Name: counter, Generated: generated}
	return nil
}

// Prepare resolves per-nexthop counters and collects devices before
// acquiring the publication lock.
func (m *preparedFIB) Prepare(request *routefb.UpdateFIBRequest, disableCounters bool) error {
	*m = preparedFIB{
		request:  request,
		names:    map[string]string{},
		counters: map[HardwareRoute]resolvedCounter{},
	}
	var entry routefb.FIBEntry
	var nexthop routefb.FIBNexthop
	for idx := range request.EntriesLength() {
		request.Entries(&entry, idx)
		for member := range entry.NexthopsLength() {
			entry.Nexthops(&nexthop, member)
			if disableCounters {
				if len(nexthop.Counter()) != 0 {
					return fmt.Errorf("nexthop for device %q carries a counter name but nexthop counters are disabled (disable_nexthop_counters)", nexthop.Device())
				}
				m.device(nexthop.Device())
				continue
			}
			if err := m.resolve(m.route(&nexthop), nexthop.Counter()); err != nil {
				return err
			}
		}
	}
	var host routefb.FIBHost
	for idx := range request.HostsLength() {
		request.Hosts(&host, idx)
		m.device(host.Nexthop(&nexthop).Device())
	}
	return nil
}

// Entries lends one ECMP list to the consumer until it advances.
func (m *preparedFIB) Entries(yield func(routeshm.Entry) bool) {
	var entry routefb.FIBEntry
	var bounds commonfb.IPRange
	var nexthop routefb.FIBNexthop
	var row routeshm.Entry
	for idx := range m.request.EntriesLength() {
		m.request.Entries(&entry, idx)
		row.Start, row.End, _ = entry.Range(&bounds).ToRange()
		row.Nexthops = row.Nexthops[:0]
		for member := range entry.NexthopsLength() {
			entry.Nexthops(&nexthop, member)
			route := m.route(&nexthop)
			row.Nexthops = append(row.Nexthops, routeshm.Nexthop{
				DstMAC: route.DestinationMAC, SrcMAC: route.SourceMAC, Device: route.Device, Counter: m.counters[route].Name,
			})
		}
		if !yield(row) {
			return
		}
	}
}

func (m *preparedFIB) Hosts(yield func(routeshm.Host) bool) {
	var host routefb.FIBHost
	var address commonfb.IPAddress
	var nexthop routefb.FIBNexthop
	for idx := range m.request.HostsLength() {
		m.request.Hosts(&host, idx)
		target, _ := host.Address(&address).ToAddr()
		route := m.route(host.Nexthop(&nexthop))
		if !yield(routeshm.Host{Address: target, Nexthop: routeshm.Nexthop{
			DstMAC: route.DestinationMAC, SrcMAC: route.SourceMAC, Device: route.Device,
		}}) {
			return
		}
	}
}
