//go:build linux && (amd64 || arm64)

// Package l3bobjecttest inspects l3b state while the test workers are idle.
package l3bobjecttest

import (
	"fmt"
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm"
)

// RealServerInfo describes a configured tunnel and its live eligibility.
type RealServerInfo struct {
	Family             l3bobjectshm.IPFamily
	DestinationAddress netip.Addr
	SourceNet          xnetip.Network
	Enabled            bool
}

// ServiceInfo holds the scheduling masks and reals of a service.
type ServiceInfo struct {
	HashMask, IndexMask uint32
	RealServers         []RealServerInfo
}

// Inspect reads a service whose caller holds its lifetime.
func Inspect(object *l3bobjectshm.VirtualServiceObject) (ServiceInfo, error) {
	service := object.View()
	info := ServiceInfo{HashMask: service.SchedulerHashMask, IndexMask: service.SchedulerIndexMask}
	for _, real := range unsafe.Slice(service.RealServers.Get(), service.RealServerCount) {
		var source, mask, destination netip.Addr
		if real.Type == layout.IpFamily(layout.L3bIp4) {
			network := *(*[2][4]byte)(unsafe.Pointer(&real.SourceNet))
			source, mask = netip.AddrFrom4(network[0]), netip.AddrFrom4(network[1])
			destination = netip.AddrFrom4(*(*[4]byte)(unsafe.Pointer(&real.DestinationAddr)))
		} else {
			network := *(*[2][16]byte)(unsafe.Pointer(&real.SourceNet))
			source, mask = netip.AddrFrom16(network[0]), netip.AddrFrom16(network[1])
			destination = netip.AddrFrom16(*(*[16]byte)(unsafe.Pointer(&real.DestinationAddr)))
		}
		network, err := xnetip.NetworkFrom(source, mask)
		if err != nil {
			return ServiceInfo{}, err
		}
		info.RealServers = append(info.RealServers, RealServerInfo{Family: l3bobjectshm.IPFamily(real.Type), DestinationAddress: destination, SourceNet: network, Enabled: real.State == layout.RealState(layout.L3bRealEnabled)})
	}
	return info, nil
}

// ReadRealRing copies the active scheduler indexes from a pinned generation.
func ReadRealRing(owner *agent.Agent, name string, capacity uint32) ([]uint32, error) {
	generation, err := owner.Instance.Pin()
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	object := generation.LookupObject(l3bobjectshm.VirtualServiceObjectType, name)
	if object == nil {
		return nil, fmt.Errorf("service %q not found", name)
	}
	service := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(object)).VirtualService
	if service.RealRing.Count > capacity {
		return nil, fmt.Errorf("ring exceeds read capacity")
	}
	return append([]uint32{}, unsafe.Slice(service.RealRing.ServerIndexes.Get(), service.RealRing.Count)...), nil
}

// ReadServiceCounter sums a published object's packet and byte counters.
func ReadServiceCounter(instance *zone.Instance, service, name string) (uint64, uint64, error) {
	generation, err := instance.Pin()
	if err != nil {
		return 0, 0, err
	}
	defer generation.Release()
	groups, err := generation.Counters([]zone.CounterTag{{Key: "object_name", Value: service}, {Key: "object_type", Value: l3bobjectshm.VirtualServiceObjectType}})
	if err != nil {
		return 0, 0, err
	}
	for _, group := range groups {
		for _, counter := range group.Counters {
			if counter.Name == name {
				var packets, bytes uint64
				for _, values := range counter.Values {
					if len(values) >= 2 {
						packets += values[0]
						bytes += values[1]
					}
				}
				return packets, bytes, nil
			}
		}
	}
	return 0, 0, fmt.Errorf("service %q counter %q not found", service, name)
}
