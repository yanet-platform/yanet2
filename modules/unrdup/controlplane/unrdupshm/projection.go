//go:build linux && (amd64 || arm64)

package unrdupshm

import (
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
)

// MatchesProjection checks immutable forwarding data independently of live credit.
func MatchesProjection(record *layout.UnrdupModuleConfig, source4 xnetip.Network4, source6 xnetip.Network6, services []unrdupconfig.Service) bool {
	var expected layout.UnrdupModuleConfig
	setSources(&expected, source4, source6)
	if record.Source4 != expected.Source4 || record.Source6 != expected.Source6 ||
		record.ServiceCount != uint64(len(services)) || record.Services.IsNil() != (len(services) == 0) ||
		record.Bound > 1 || (record.Bound == 1) != (len(services) > 0) {
		return false
	}
	indices := map[string]uint64{"": 0}
	for _, service := range services {
		if _, ok := indices[service.Ingress]; !ok {
			indices[service.Ingress] = uint64(len(indices))
		}
	}
	module := &record.CpModule
	if module.DeviceCount != uint64(len(indices)) || module.Devices.IsNil() {
		return false
	}
	devices := unsafe.Slice(module.Devices.Get(), len(indices))
	for name, idx := range indices {
		if shm.String(devices[idx].Name[:]) != name {
			return false
		}
	}
	stored := unsafe.Slice(record.Services.Get(), len(services))
	for idx, service := range services {
		entry := &stored[idx]
		if entry.Incarnation != service.Incarnation || entry.ModuleIncarnation != service.ModuleIncarnation ||
			entry.FanoutRate != service.FanoutRate || entry.FanoutBurst != service.FanoutBurst || entry.Ingress != indices[service.Ingress] {
			return false
		}
		peers, locals, err := membership(&service)
		if err != nil || !matchesAddresses(entry.Peers.Get(), entry.PeerCount, peers) || !matchesAddresses(entry.Locals.Get(), entry.LocalCount, locals) {
			return false
		}
	}
	return matchesRules(record.Endpoints4.Get(), record.Endpoint4Count, record.Classifier4.IsNil(), familyRules(services, true)) &&
		matchesRules(record.Endpoints6.Get(), record.Endpoint6Count, record.Classifier6.IsNil(), familyRules(services, false))
}

func matchesAddresses(first *layout.UnrdupPeer, count uint64, addresses []netip.Addr) bool {
	if count != uint64(len(addresses)) || (first == nil) != (count == 0) {
		return false
	}
	for idx, peer := range unsafe.Slice(first, len(addresses)) {
		var expected layout.UnrdupPeer
		expected.Family = setAddr(&expected.Addr, addresses[idx])
		if peer != expected {
			return false
		}
	}
	return true
}

func matchesRules(first *layout.UnrdupEndpoint, count uint64, absent bool, rules []endpointRule) bool {
	if count != uint64(len(rules)) || (first == nil) != (count == 0) || absent != (count == 0) {
		return false
	}
	for idx, endpoint := range unsafe.Slice(first, len(rules)) {
		if endpoint != rules[idx].Endpoint {
			return false
		}
	}
	return true
}
