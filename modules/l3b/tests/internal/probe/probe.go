package probe

/*
#cgo CFLAGS: -I../../../../../ -I../../../../../lib
#cgo CFLAGS: -I../../../../../modules/l3b/dataplane
#cgo CFLAGS: -I../../../../../build/subprojects/dpdk/lib
#cgo CFLAGS: -D_GNU_SOURCE -march=haswell
#cgo CFLAGS: -I../../../../../build/subprojects/dpdk -I../../../../../subprojects/dpdk/config
#cgo CFLAGS: -I../../../../../subprojects/dpdk/lib/eal/include -I../../../../../subprojects/dpdk/lib/eal/linux/include -I../../../../../subprojects/dpdk/lib/eal/x86/include
#cgo CFLAGS: -I../../../../../subprojects/dpdk/lib/mbuf -I../../../../../subprojects/dpdk/lib/mempool -I../../../../../subprojects/dpdk/lib/ring
#cgo CFLAGS: -I../../../../../subprojects/dpdk/lib/log -I../../../../../subprojects/dpdk/lib/net
#cgo LDFLAGS: -L../../../../../build/objects/l3b/api -ll3b_objects
#cgo LDFLAGS: -L../../../../../build/lib/classify -lclassify_compiler
#cgo LDFLAGS: -L../../../../../build/lib/statemap -lstatemap
#cgo LDFLAGS: -L../../../../../build/lib/l3state -ll3state
#cgo LDFLAGS: -L../../../../../build/lib/counters -lcounters
#include <stdlib.h>
#include "probe.h"
*/
import "C"

import (
	"runtime"
	"unsafe"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
)

// Masks bypass typed network validation at the actual C entrypoints.
type Masks struct {
	IPv4 [4]byte
	IPv6 [16]byte
}

// Witness records decoder progress and the actual injected allocation count.
type Witness struct {
	IPv4Decoded bool
	IPv6Entered bool
	Faults      int
}

func witness(value C.struct_l3b_probe_witness) Witness {
	return Witness{value.ip4_decode_succeeded != 0, value.ip6_decode_entered != 0, int(value.injected_allocations)}
}

// NewTable owns a real session table independent of service construction.
func NewTable(agent *ffi.Agent, name string) (ffi.ObjectConfig, error) {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	var cError *C.yanet_error
	object := C.l3b_probe_table_create((*C.struct_agent)(agent.AsRawPtr()), cName, &cError)
	if object == nil {
		return ffi.ObjectConfig{}, cerrors.FromC(unsafe.Pointer(cError))
	}
	return ffi.NewObjectConfig(unsafe.Pointer(object)), nil
}

// FreeTable releases only the caller-owned table.
func FreeTable(table *ffi.ObjectConfig) error {
	return table.Free(func(pointer unsafe.Pointer) (int, unsafe.Pointer, error) {
		var cError *C.yanet_error
		result, errno := C.l3b_probe_table_free((*C.struct_cp_object)(pointer), &cError)
		return int(result), unsafe.Pointer(cError), errno
	})
}

// SeedTable installs a live sentinel whose backend and deadline must survive.
func SeedTable(table ffi.ObjectConfig) bool {
	return C.l3b_probe_table_seed((*C.struct_cp_object)(table.AsRawPtr())) == 0
}

// HasSentinel checks the live flow without altering its deadline or backend.
func HasSentinel(table ffi.ObjectConfig) bool {
	return C.l3b_probe_table_has_sentinel((*C.struct_cp_object)(table.AsRawPtr())) != 0
}

// NewService borrows the table and pins raw descriptors for one synchronous call.
func NewService(agent *ffi.Agent, table ffi.ObjectConfig, name string, masks Masks, failIPv6 bool) (ffi.ObjectConfig, Witness, error) {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	var network4 C.struct_net4
	var network6 C.struct_net6
	for idx, value := range masks.IPv4 {
		network4.mask[idx] = C.uint8_t(value)
	}
	for idx, value := range masks.IPv6 {
		network6.mask[idx] = C.uint8_t(value)
	}
	ports := C.struct_filter_port_range{from: 1, to: 65535}
	rule := C.struct_l3b_source_filter_rule{
		net4s:       C.struct_filter_net4s{items: &network4, count: 1},
		net6s:       C.struct_filter_net6s{items: &network6, count: 1},
		port_ranges: C.struct_filter_port_ranges{items: &ports, count: 1},
	}
	service := C.struct_l3b_virtual_service{source_filter_rules: &rule, source_filter_rule_count: 1, ring_capacity: 4}
	config := C.struct_l3b_virtual_service_create_config{
		agent: (*C.struct_agent)(agent.AsRawPtr()), name: cName,
		session_table: (*C.struct_cp_object)(table.AsRawPtr()), virtual_service: &service,
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&network4)
	pinner.Pin(&network6)
	pinner.Pin(&ports)
	pinner.Pin(&rule)
	pinner.Pin(&service)
	pinner.Pin(&config)
	var cWitness C.struct_l3b_probe_witness
	var cError *C.yanet_error
	var fail C.int
	if failIPv6 {
		fail = 1
	}
	object := C.l3b_probe_service_create(&config, fail, &cWitness, &cError)
	if object == nil {
		return ffi.ObjectConfig{}, witness(cWitness), cerrors.FromC(unsafe.Pointer(cError))
	}
	return ffi.NewObjectConfig(unsafe.Pointer(object)), witness(cWitness), nil
}

// FreeService never releases its borrowed session table.
func FreeService(service *ffi.ObjectConfig) error {
	return service.Free(func(pointer unsafe.Pointer) (int, unsafe.Pointer, error) {
		var cError *C.yanet_error
		result, errno := C.l3b_probe_service_free((*C.struct_cp_object)(pointer), &cError)
		return int(result), unsafe.Pointer(cError), errno
	})
}

// NewModule owns a fresh unpublished candidate for a single update.
func NewModule(agent *ffi.Agent, name string) (ffi.ModuleConfig, error) {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	var cError *C.yanet_error
	module := C.l3b_probe_module_new((*C.struct_agent)(agent.AsRawPtr()), cName, &cError)
	if module == nil {
		return ffi.ModuleConfig{}, cerrors.FromC(unsafe.Pointer(cError))
	}
	return ffi.NewModuleConfig(unsafe.Pointer(module)), nil
}

// UpdateModule links a published service using pinned synchronous descriptors.
func UpdateModule(module ffi.ModuleConfig, serviceName string, masks Masks, failIPv6 bool) (Witness, error) {
	cName := C.CString(serviceName)
	defer C.free(unsafe.Pointer(cName))
	var network4 C.struct_net4
	var network6 C.struct_net6
	for idx, value := range masks.IPv4 {
		network4.mask[idx] = C.uint8_t(value)
	}
	for idx, value := range masks.IPv6 {
		network6.mask[idx] = C.uint8_t(value)
	}
	protocols := C.struct_filter_proto_range{from: 0x0600, to: 0x06ff}
	rule := C.struct_l3b_destination_filter_rule{
		net4s:           C.struct_filter_net4s{items: &network4, count: 1},
		net6s:           C.struct_filter_net6s{items: &network6, count: 1},
		proto_ranges:    C.struct_filter_proto_ranges{items: &protocols, count: 1},
		virtual_service: cName,
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&network4)
	pinner.Pin(&network6)
	pinner.Pin(&protocols)
	pinner.Pin(&rule)
	var cWitness C.struct_l3b_probe_witness
	var cError *C.yanet_error
	var fail C.int
	if failIPv6 {
		fail = 1
	}
	result := C.l3b_probe_module_update((*C.struct_cp_module)(module.AsRawPtr()), &rule, 1, fail, &cWitness, &cError)
	if result != 0 {
		return witness(cWitness), cerrors.FromC(unsafe.Pointer(cError))
	}
	return witness(cWitness), nil
}

// FreeModule also releases links allocated before a failed update.
func FreeModule(module *ffi.ModuleConfig) error {
	return module.Free(func(pointer unsafe.Pointer) (int, unsafe.Pointer, error) {
		var cError *C.yanet_error
		result, errno := C.l3b_probe_module_free((*C.struct_cp_module)(pointer), &cError)
		return int(result), unsafe.Pointer(cError), errno
	})
}
