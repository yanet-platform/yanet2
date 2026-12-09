//go:build cgo && linux && (amd64 || arm64)

package main

/*
#cgo CFLAGS: -I../../../..

#cgo LDFLAGS: -Wl,-E

#include <errno.h>
#include <stdlib.h>

#include "lib/dataplane/config/zone.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/dataplane_ut/stages.h"
#include "lib/logging/log.h"

void
keep_refs(void **ptrs) {
	extern struct module *new_module_blackhole(void);
	extern struct module *new_module_l3b(void);
	extern struct module *new_module_decap(void);
	extern struct module *new_module_dscp(void);
	extern struct module *new_module_acl(void);
	extern struct module *new_module_fwstate(void);
	extern struct module *new_module_forward(void);
	extern struct module *new_module_mirror(void);
	extern struct module *new_module_route(void);
	extern struct module *new_module_route_mpls(void);
	extern struct module *new_module_nat64(void);
	extern struct module *new_module_pdump(void);
	extern struct module *new_module_unrdup(void);

	extern struct device *new_device_plain(void);
	extern struct device *new_device_vlan(void);
	extern struct device *new_device_vxlan(void);
	extern struct device *new_device_trafgen(void);

	extern struct object *new_object_fwstate_map_v4(void);
	extern struct object *new_object_fwstate_map_v6(void);
	extern struct object *new_object_l3b_session_table(void);
	extern struct object *new_object_l3b_virtual_service(void);
	extern struct object *new_object_ring(void);
	extern struct object *new_object_route_fib(void);

	// Links the fwstate callback registry, which nothing else names.
	//
	// cgo links archives by reference, never whole, so an archive member
	// is linked only when something names one of its symbols. The
	// registry's constructor installs the callbacks the fwstate tables
	// call; without this reference the tables would find none.
	extern void fwstate_fwmap_registry_ensure(void);

	static void *funcs[] = {
		new_module_blackhole,
		new_module_l3b,
		new_module_decap,
		new_module_dscp,
		new_module_acl,
		new_module_fwstate,
		new_module_forward,
		new_module_mirror,
		new_module_route,
		new_module_route_mpls,
		new_module_nat64,
		new_module_pdump,
		new_module_unrdup,

		new_device_plain,
		new_device_vlan,
		new_device_vxlan,
		new_device_trafgen,

		new_object_fwstate_map_v4,
		new_object_fwstate_map_v6,
		new_object_l3b_session_table,
		new_object_l3b_virtual_service,
		new_object_ring,
		new_object_route_fib,

		fwstate_fwmap_registry_ensure,
	};

	*ptrs = funcs;
}
*/
import "C"

import (
	"time"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
)

// enableLog makes the harness's C log write warnings and worse to the
// error output.
func enableLog() {
	name := C.CString("warn")
	defer C.free(unsafe.Pointer(name))
	C.log_enable_name(name)
}

// optimized reports whether the linked dataplane is suitable for timing.
func optimized() uint64 {
	return uint64(C.dataplane_ut_build_optimized())
}

// harness is the dataplane test harness in the client's storage, with the
// round result and the benchmark batch it holds between requests.
type harness struct {
	ut      *C.struct_dataplane_ut
	result  C.struct_dataplane_ut_round_result
	batch   *C.struct_dataplane_ut_batch
	devices *C.uint16_t
}

// list returns the packet list from the first packet to the last's link.
func (m *helper) list(request *helperproto.Request) C.struct_packet_list {
	return C.struct_packet_list{
		first: (*C.struct_packet)(m.pointer(request.First)),
		last:  (**C.struct_packet)(m.pointer(request.Last)),
	}
}

// answer runs the request on the harness and reports how it went.
func (m *helper) answer(request *helperproto.Request) helperproto.Report {
	var report helperproto.Report
	var list C.struct_packet_list
	status := C.int(0)
	switch request.Op {
	case uint64(helperproto.OpQuit):
		C.dataplane_ut_free(m.ut)
		m.ut = nil
	case uint64(helperproto.OpStart):
		m.ut = C.dataplane_ut_new((*C.struct_dataplane_ut_config)(m.pointer(request.Address)))
		if m.ut == nil {
			status = -C.EINVAL
		}
	case uint64(helperproto.OpDeliver):
		C.dp_config_wait_for_gen((*C.struct_dp_config)(unsafe.Pointer(&m.storage[0])), (*C.struct_cp_config_gen)(m.pointer(request.Address)))
	case uint64(helperproto.OpReassign):
		if C.dataplane_ut_reassign(m.ut) != 0 {
			status = -C.ENOENT
		}
	case uint64(helperproto.OpTime):
		C.dataplane_ut_set_time_ns(m.ut, C.uint64_t(request.Value))
	case uint64(helperproto.OpProbePrepare):
		name := (*C.char)(m.pointer(request.Address))
		if C.dataplane_ut_module_prepare_probe(m.ut, name, C.uint64_t(request.Value), C.int(request.Flags)) != 0 {
			status = -C.ENOENT
		}
	case uint64(helperproto.OpPrepareCalls):
		calls := (*C.struct_dataplane_ut_probe_call)(m.pointer(request.Address))
		count := C.dataplane_ut_probe_calls(m.ut, calls, C.size_t(request.Count))
		if count < 0 {
			status = -C.EOVERFLOW
		}
		report.Value = uint64(count)
	case uint64(helperproto.OpAllocationBudget):
		status = C.dataplane_ut_set_allocation_budget(m.ut, C.int64_t(request.Value))
	case uint64(helperproto.OpPoolCount):
	case uint64(helperproto.OpParse):
		list = m.list(request)
		m.unpoisonList(request.First)
		report.Value = uint64(C.dataplane_ut_parse(&list, (*C.uint8_t)(m.pointer(request.Address))))
	case uint64(helperproto.OpRound):
		list, status = m.input(request, request.Flags != 0)
		if status == 0 {
			C.dataplane_ut_run(m.ut, C.size_t(request.Worker), (*C.uint16_t)(m.pointer(request.Address)), &list, &m.result)
		}
	case uint64(helperproto.OpBeginRound):
		status = C.dataplane_ut_begin_round(m.ut, C.size_t(request.Worker))
	case uint64(helperproto.OpStage):
		list, status = m.input(request, false)
		stage := C.struct_dataplane_ut_stage{
			worker_idx: C.size_t(request.Worker), device_id: C.uint16_t(request.Device),
			output: request.Value != 0, packet_flags: C.uint16_t(request.Flags),
		}
		if status == 0 {
			status = C.dataplane_ut_run_stage(m.ut, &stage, &list, &m.result)
		}
	case uint64(helperproto.OpRelease):
		C.dataplane_ut_round_result_free(m.ut, &m.result)
	case uint64(helperproto.OpFree):
		m.free(m.list(request))
	case uint64(helperproto.OpBenchPrepare):
		list = m.list(request)
		m.batch = C.dataplane_ut_batch_new(C.size_t(request.Count), C.int(request.Flags))
		m.devices = (*C.uint16_t)(m.pointer(request.Address))
		unpoison(unsafe.Slice((*byte)(m.pointer(request.Address)), 2*request.Count))
		if m.batch == nil {
			status = -C.ENOMEM
		} else if status = C.dataplane_ut_batch_add_list(m.batch, &list); status != 0 {
			C.dataplane_ut_batch_free(m.batch)
			m.batch = nil
		}
		if status != 0 {
			m.devices = nil
		}
	case uint64(helperproto.OpBenchRun):
		start := time.Now()
		status = C.dataplane_ut_batch_run(m.ut, m.batch, 0, m.devices, C.uint64_t(request.Value))
		report.Value = uint64(time.Since(start))
	case uint64(helperproto.OpBenchRelease):
		C.dataplane_ut_batch_free(m.batch)
		m.batch = nil
	}
	report.Status = int64(status)
	if m.ut != nil {
		report.Outstanding = uint64(C.dataplane_ut_mempool_outstanding(m.ut))
	}
	report.Output = uint64(uintptr(unsafe.Pointer(m.result.output.first)))
	report.Drop = uint64(uintptr(unsafe.Pointer(m.result.drop.first)))
	return report
}

// input returns the packets a request hands over: the frames of its table
// built in the pool, or else its list, parsed unless it is already. A frame
// or a packet that cannot enter refuses the request, the packets freed.
func (m *helper) input(request *helperproto.Request, parsed bool) (C.struct_packet_list, C.int) {
	var list C.struct_packet_list
	if request.Frames == 0 {
		list = m.list(request)
		m.unpoisonList(request.First)
		if !parsed && C.dataplane_ut_parse(&list, nil) != C.size_t(request.Count) {
			m.free(list)
			return C.struct_packet_list{}, -C.EINVAL
		}
		return list, 0
	}
	for _, frame := range unsafe.Slice((*helperproto.DataplaneHelperFrame)(m.pointer(request.Frames)), request.Count) {
		var packet *C.struct_packet
		if status := C.dataplane_ut_frame_packet(m.ut, (*C.uint8_t)(m.pointer(frame.Data)), C.size_t(frame.Length), &packet); status != 0 {
			m.free(list)
			return C.struct_packet_list{}, status
		}
		C.packet_list_add(&list, packet)
	}
	return list, 0
}

// free frees the packets of the list.
func (m *helper) free(list C.struct_packet_list) {
	result := C.struct_dataplane_ut_round_result{output: list}
	C.dataplane_ut_round_result_free(m.ut, &result)
}
