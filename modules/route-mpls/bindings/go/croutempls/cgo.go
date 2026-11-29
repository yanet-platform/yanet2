package croutempls

//#cgo CFLAGS: -I../../../../../
//
//#include <errno.h>
//
//#include "api/agent.h"
//#include "modules/route-mpls/api/controlplane.h"
//
//static inline void
//set_ip4_tunnel(struct route_mpls_nexthop_config *nexthop, const uint8_t *src, const uint8_t *dst) {
//	memcpy(&nexthop->ip4_tunnel.src, src, 4);
//	memcpy(&nexthop->ip4_tunnel.dst, dst, 4);
//}
//
//static inline void
//set_ip6_tunnel(struct route_mpls_nexthop_config *nexthop, const uint8_t *src, const uint8_t *dst) {
//	memcpy(&nexthop->ip6_tunnel.src, src, 16);
//	memcpy(&nexthop->ip6_tunnel.dst, dst, 16);
//}
import "C"

import (
	"fmt"
	"runtime"
	"unsafe"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	cfilter "github.com/yanet-platform/yanet2/bindings/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
)

// ModuleConfig is an opaque handle to the route-mpls module configuration in
// shared memory.
type ModuleConfig struct {
	ptr ffi.ModuleConfig
}

// NewModuleConfig allocates a new route-mpls module configuration via the C API.
func NewModuleConfig(agent *ffi.Agent, name string) (*ModuleConfig, error) {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	var cErr *C.yanet_error
	ptr := C.route_mpls_module_config_new((*C.struct_agent)(agent.AsRawPtr()), cName, &cErr)
	if ptr == nil {
		return nil, fmt.Errorf("failed to initialize module config: %w", cerrors.FromC(unsafe.Pointer(cErr)))
	}

	return &ModuleConfig{
		ptr: ffi.NewModuleConfig(unsafe.Pointer(ptr)),
	}, nil
}

func (m *ModuleConfig) asRawPtr() *C.struct_cp_module {
	return (*C.struct_cp_module)(m.ptr.AsRawPtr())
}

// AsFFIModule returns the underlying common module config handle.
func (m *ModuleConfig) AsFFIModule() ffi.ModuleConfig {
	return m.ptr
}

// Free destroys the module config, or reports ffi.ErrStillReferenced while a
// live generation still holds it. Safe to call multiple times.
func (m *ModuleConfig) Free() error {
	return m.ptr.Free(func(ptr unsafe.Pointer) (int, unsafe.Pointer, error) {
		var cErr *C.yanet_error
		rc, errno := C.route_mpls_module_config_free((*C.struct_cp_module)(ptr), &cErr)
		return int(rc), unsafe.Pointer(cErr), errno
	})
}

// Update marshals rules into C structs and calls route_mpls_module_config_update.
func (m *ModuleConfig) Update(rules []Rule) error {
	pinner := &runtime.Pinner{}
	defer pinner.Unpin()

	cRules := make([]C.struct_route_mpls_rule, len(rules))

	for idx, rule := range rules {
		cNextHops := make([]C.struct_route_mpls_nexthop_config, len(rule.Nexthops))

		for jdx, nexthop := range rule.Nexthops {
			cNextHops[jdx].weight = C.uint64_t(nexthop.Weight)
			cCounter := C.CString(nexthop.Counter)
			C.strncpy(&cNextHops[jdx].counter[0], cCounter, C.COUNTER_NAME_LEN)
			C.free(unsafe.Pointer(cCounter))

			if nexthop.Kind == KindNone {
				cNextHops[jdx].kind = C.ROUTE_MPLS_TYPE_NONE
				continue
			}

			// The tunnel setters copy as many bytes of each address as the
			// tunnel's family takes, so both addresses must be of it.
			switch {
			case nexthop.Source.Is4() && nexthop.Destination.Is4():
				cNextHops[jdx].kind = C.ROUTE_MPLS_TYPE_V4
				C.set_ip4_tunnel(&cNextHops[jdx], (*C.uint8_t)(&nexthop.Source.AsSlice()[0]), (*C.uint8_t)(&nexthop.Destination.AsSlice()[0]))
			case nexthop.Source.Is6() && nexthop.Destination.Is6():
				cNextHops[jdx].kind = C.ROUTE_MPLS_TYPE_V6
				C.set_ip6_tunnel(&cNextHops[jdx], (*C.uint8_t)(&nexthop.Source.AsSlice()[0]), (*C.uint8_t)(&nexthop.Destination.AsSlice()[0]))
			default:
				return fmt.Errorf(
					"rule %d nexthop %d: tunnel source %v and destination %v are not addresses of one family",
					idx, jdx, nexthop.Source, nexthop.Destination,
				)
			}

			cNextHops[jdx].mpls_label = C.uint32_t(nexthop.MPLSLabel)
		}

		cRule := &cRules[idx]
		cfilter.CBuildNet4s(&cRule.net4s, rule.Dst4s, pinner)
		cfilter.CBuildNet6s(&cRule.net6s, rule.Dst6s, pinner)

		// An empty list reaches C as NULL, which refuses it.
		if len(cNextHops) > 0 {
			pinner.Pin(&cNextHops[0])
			cRule.nexthops = &cNextHops[0]
		}
		cRule.nexthop_count = C.uint64_t(len(cNextHops))
	}

	var cRulesPtr *C.struct_route_mpls_rule
	if len(cRules) > 0 {
		cRulesPtr = &cRules[0]
	}

	var cErr *C.yanet_error
	rc := C.route_mpls_module_config_update(
		m.asRawPtr(),
		cRulesPtr,
		C.uint64_t(len(cRules)),
		&cErr,
	)
	if rc != 0 {
		return fmt.Errorf("failed to update config: %w", cerrors.FromC(unsafe.Pointer(cErr)))
	}
	return nil
}
