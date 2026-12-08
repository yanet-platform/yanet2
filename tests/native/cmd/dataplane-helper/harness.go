//go:build cgo && linux && (amd64 || arm64)

package main

/*
#cgo CFLAGS: -I../../../..

#cgo LDFLAGS: -Wl,-E

#include <errno.h>
#include <stdlib.h>
#include <string.h>
#include <stdint.h>

#include "common/memory_block.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/logging/log.h"

// The frames of a round: they lie back to back in data, lens[idx] bytes
// each, received on devices[idx]. failed is the index of a frame that could
// not enter the round.
struct dataplane_ut_frames {
	const uint8_t *data;
	const uint32_t *lens;
	const uint16_t *devices;
	uint32_t count;
	uint32_t failed;
};

// dataplane_ut_build_frames builds packets of the frames in mbufs of the
// harness pool onto the output list of built, which it initialises.
//
// A frame that cannot become a packet fails the build with the return
// value of dataplane_ut_frame_packet and leaves built empty.
static int
dataplane_ut_build_frames(
	struct dataplane_ut *ut,
	struct dataplane_ut_frames *frames,
	struct dataplane_ut_round_result *built
) {
	packet_list_init(&built->output);
	packet_list_init(&built->drop);
	const uint8_t *data = frames->data;
	for (uint32_t idx = 0; idx < frames->count; ++idx) {
		struct packet *packet;
		int rc = dataplane_ut_frame_packet(
			ut, data, frames->lens[idx], &packet
		);
		if (rc != 0) {
			frames->failed = idx;
			dataplane_ut_round_result_free(built);
			return rc;
		}
		packet_list_add(&built->output, packet);
		data += frames->lens[idx];
	}
	return 0;
}

// dataplane_ut_run_frames runs one round of frames in mbufs of the harness
// pool.
//
// A frame that cannot enter the round fails it before it runs, with the
// return value of dataplane_ut_frame_packet.
static int
dataplane_ut_run_frames(
	struct dataplane_ut *ut,
	size_t worker,
	struct dataplane_ut_frames *frames,
	struct dataplane_ut_round_result *result
) {
	struct dataplane_ut_round_result built;
	int rc = dataplane_ut_build_frames(ut, frames, &built);
	if (rc != 0) {
		return rc;
	}
	dataplane_ut_run(ut, worker, frames->devices, &built.output, result);
	return 0;
}

// dataplane_ut_run_module_frames runs one call of a module's handler on
// frames in mbufs of the harness pool.
//
// A frame that cannot become a packet fails the call before it runs,
// with the return value of dataplane_ut_frame_packet.
static int
dataplane_ut_run_module_frames(
	struct dataplane_ut *ut,
	size_t worker,
	const struct cp_module *cp_module,
	struct dataplane_ut_frames *frames,
	struct dataplane_ut_round_result *result
) {
	struct dataplane_ut_round_result built;
	int rc = dataplane_ut_build_frames(ut, frames, &built);
	if (rc != 0) {
		return rc;
	}
	return dataplane_ut_run_module(
		ut, worker, cp_module, &built.output, result
	);
}

// dataplane_ut_run_frame_rounds runs rounds pipeline rounds on worker 0
// over packets of the frames in mbufs of the harness pool, recycled as
// dataplane_ut_run_rounds recycles them, and leaves the packet set on the
// output list of held, which it initialises.
//
// It returns the build's failure, which leaves held empty, or the run's.
static int
dataplane_ut_run_frame_rounds(
	struct dataplane_ut *ut,
	struct dataplane_ut_frames *frames,
	uint64_t rounds,
	int reset,
	struct dataplane_ut_round_result *held
) {
	int rc = dataplane_ut_build_frames(ut, frames, held);
	if (rc != 0) {
		return rc;
	}
	return dataplane_ut_run_rounds(
		ut, 0, frames->devices, &held->output, rounds, reset
	);
}

// dataplane_ut_set_hashes writes hashes[i] into the hash field of the
// i-th packet in list, stopping at count or the end of the list,
// whichever comes first.
static void
dataplane_ut_set_hashes(
	struct packet_list *list, const uint32_t *hashes, size_t count
) {
	struct packet *p = list->first;
	for (size_t i = 0; i < count && p != NULL; i++) {
		p->hash = hashes[i];
		p = p->next;
	}
}

// alloc_cptr_array copies n pointers from src (Go-backed) into a fresh
// C-heap array and returns it.  The caller frees with free_cptr_array.
static const char **
alloc_cptr_array(char **src, size_t n) {
	const char **dst = (const char **)malloc(n * sizeof(char *));
	if (dst == NULL) {
		return NULL;
	}
	for (size_t i = 0; i < n; i++) {
		dst[i] = src[i];
	}
	return dst;
}

static void
free_cptr_array(const char **arr) {
	free(arr);
}

// alloc_worker_spec_array copies n entries from src (Go-backed) into a
// fresh C-heap array and returns it. The caller frees with
// free_worker_spec_array.
static struct dataplane_ut_worker_spec *
alloc_worker_spec_array(const struct dataplane_ut_worker_spec *src, size_t n) {
	struct dataplane_ut_worker_spec *dst =
		(struct dataplane_ut_worker_spec *)malloc(
			n * sizeof(struct dataplane_ut_worker_spec)
		);
	if (dst == NULL) {
		return NULL;
	}
	memcpy(dst, src, n * sizeof(struct dataplane_ut_worker_spec));
	return dst;
}

static void
free_worker_spec_array(struct dataplane_ut_worker_spec *arr) {
	free(arr);
}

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
	"bytes"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"syscall"
	"time"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
)

// WorkerSpec assigns one worker's ingress device and queue, mirroring the
// per-worker rx/tx port binding the real dataplane sets up before entering
// its poll loop.
//
// DeviceID indexes into Config.Devices.
type WorkerSpec struct {
	DeviceID uint16
	QueueID  uint16
}

// Config holds parameters for constructing a Harness.
//
// WorkerCount must be >= 1.
// Devices, Modules, DevicesToLoad, and ObjectsToLoad may be empty.
type Config struct {
	CPMemory    uint64
	DPMemory    uint64
	WorkerCount uint64
	// PacketRecircLimit bounds total redirects across a packet lineage. Zero
	// selects the production default; nonzero values use the production range.
	PacketRecircLimit uint16
	Devices           []string
	Modules           []string
	DevicesToLoad     []string
	// ObjectsToLoad lists object types (e.g. "fwstate_map_v4") loaded through
	// their constructors; a repeated name loads once.
	//
	// A name with no constructor in the test binary or a plugin fails
	// harness creation.
	ObjectsToLoad []string
	// PluginDir is the directory scanned for .so plugins providing modules or
	// object types. An empty value loads only the statically-linked built-ins.
	PluginDir string
	// Workers optionally assigns each worker's device and queue.
	//
	// When nil, every worker defaults to device 0 with queue id equal to
	// its index — the harness's long-standing single-device behavior.
	// When set, its length must equal WorkerCount.
	Workers []WorkerSpec
	// ReclaimLostPackets makes segmented rounds free the
	// input packets a round leaves on neither the output nor the drop list.
	//
	// For a module that forgets packets on purpose, which would leak them
	// otherwise. Leave it off for a module that keeps packets beyond the
	// round: it would free what the module still holds.
	ReclaimLostPackets bool
	// Storage optionally holds the harness in memory the caller owns, of
	// at least CPMemory + DPMemory bytes, zero-filled, aligned to 64 bytes
	// and outside the Go heap, as a mapping is.
	//
	// The harness lays its storage out there and neither zeroes nor frees
	// it; the caller keeps it until the harness is freed, and may allocate
	// in the control-plane zone from another process once it is set up.
	Storage []byte
}

// ErrInvalidArgument marks storage, an offset, a worker or a device the
// harness refuses before it reaches C.
var ErrInvalidArgument = errors.New("invalid argument")

// EnableLog makes the harness's C log write the level named, one of trace,
// debug, info, warn and error, and every level above it to the error
// output, without colours when that output is no terminal.
func EnableLog(level string) {
	name := C.CString(level)
	defer C.free(unsafe.Pointer(name))
	C.log_enable_name(name)
}

// RawResult holds the first-segment bytes and metadata of a segmented round.
type RawResult struct {
	Output [][]byte
	Drop   [][]byte
	// OutputDescriptors and DropDescriptors hold the descriptor of each packet
	// of Output and Drop, in the same order.
	OutputDescriptors []PacketDescriptor
	DropDescriptors   []PacketDescriptor
	// InputSlack is what the allocation of each input's first segment holds
	// behind its buffer, in input order: zero when the buffer ends where the
	// allocation does.
	//
	// Exact under AddressSanitizer, which sizes an allocation as asked; the
	// libc allocator's rounding is reported as slack.
	InputSlack []uint16
}

// PacketDescriptor is what the dataplane keeps about a packet beside its
// bytes.
type PacketDescriptor = helperproto.PacketDescriptor

// Harness is a handle to an in-process dataplane harness.
//
// Never move this object in memory after construction — the underlying C
// struct holds self-referential pointers.
type Harness struct {
	ptr *C.struct_dataplane_ut
	// Registered topology device count. Device ids passed to bench runs
	// must stay below it. An empty Devices config still exposes the
	// implicit device slot zero.
	deviceCount int
	// Registered worker count. Worker indices passed to run calls must
	// stay below it.
	workerCount int
	// Whether a segmented round frees the input packets left on no list.
	reclaimLostPackets bool
	// The sizes of the dataplane zone and of the whole storage, which the
	// control-plane zone ends.
	dpMemory    uint64
	storageSize uint64
}

// NewHarness constructs a Harness from cfg.
// Free must be called when the test is done.
func NewHarness(cfg Config) (*Harness, error) {
	if cfg.PacketRecircLimit != 0 &&
		(cfg.PacketRecircLimit < uint16(C.PACKET_RECIRC_LIMIT_MIN) ||
			cfg.PacketRecircLimit > uint16(C.PACKET_RECIRC_LIMIT_MAX)) {
		return nil, fmt.Errorf(
			"packet recirculation limit %d is outside range %d..%d",
			cfg.PacketRecircLimit,
			uint16(C.PACKET_RECIRC_LIMIT_MIN),
			uint16(C.PACKET_RECIRC_LIMIT_MAX),
		)
	}
	if cfg.Workers != nil && uint64(len(cfg.Workers)) != cfg.WorkerCount {
		return nil, fmt.Errorf(
			"workers length %d does not match worker count %d",
			len(cfg.Workers),
			cfg.WorkerCount,
		)
	}

	deviceCount := len(cfg.Devices)
	if deviceCount == 0 {
		deviceCount = 1
	}

	storageSize := cfg.CPMemory + cfg.DPMemory
	// The arena must fit a Go slice. This also leaves room in size_t
	// to round an owned allocation up to its alignment.
	if storageSize < cfg.DPMemory || storageSize > math.MaxInt {
		return nil, fmt.Errorf("%w: zone sizes %d and %d exceed addressable storage", ErrInvalidArgument, cfg.DPMemory, cfg.CPMemory)
	}
	if cfg.Storage != nil && uint64(len(cfg.Storage)) < storageSize {
		return nil, fmt.Errorf(
			"%w: storage of %d bytes is shorter than %d",
			ErrInvalidArgument,
			len(cfg.Storage),
			storageSize,
		)
	}

	// Workers and packets index the same per-device scheduling arrays.
	for idx, worker := range cfg.Workers {
		if int(worker.DeviceID) >= deviceCount {
			return nil, fmt.Errorf(
				"worker %d device id %d exceeds topology device count %d",
				idx,
				worker.DeviceID,
				deviceCount,
			)
		}
	}

	// Convert Go string slices to C string arrays. The *C.char values are
	// C-heap strings. toCStringArray returns Go-backed pointer slices, so
	// we copy the pointers into C-heap arrays to satisfy the CGO rule that
	// no Go pointer may appear inside a value passed to C.
	cDevices, freeDevices := toCStringArray(cfg.Devices)
	defer freeDevices()

	cModules, freeModules := toCStringArray(cfg.Modules)
	defer freeModules()

	cDevicesToLoad, freeDevicesToLoad := toCStringArray(cfg.DevicesToLoad)
	defer freeDevicesToLoad()

	cObjectsToLoad, freeObjectsToLoad := toCStringArray(cfg.ObjectsToLoad)
	defer freeObjectsToLoad()

	cCfg := C.struct_dataplane_ut_config{
		cp_memory:             C.size_t(cfg.CPMemory),
		dp_memory:             C.size_t(cfg.DPMemory),
		worker_count:          C.size_t(cfg.WorkerCount),
		packet_recirc_limit:   C.uint16_t(cfg.PacketRecircLimit),
		device_count:          C.size_t(len(cfg.Devices)),
		module_count:          C.size_t(len(cfg.Modules)),
		devices_to_load_count: C.size_t(len(cfg.DevicesToLoad)),
		objects_to_load_count: C.size_t(len(cfg.ObjectsToLoad)),
	}

	// Assign C-heap copies of the pointer arrays so the C struct contains
	// no Go pointers, satisfying the CGO pointer-passing rules.
	if len(cfg.Devices) > 0 {
		cArr := C.alloc_cptr_array(&cDevices[0], C.size_t(len(cDevices)))
		defer C.free_cptr_array(cArr)
		cCfg.devices = cArr
	}
	if len(cfg.Modules) > 0 {
		cArr := C.alloc_cptr_array(&cModules[0], C.size_t(len(cModules)))
		defer C.free_cptr_array(cArr)
		cCfg.modules = cArr
	}
	if len(cfg.DevicesToLoad) > 0 {
		cArr := C.alloc_cptr_array(&cDevicesToLoad[0], C.size_t(len(cDevicesToLoad)))
		defer C.free_cptr_array(cArr)
		cCfg.devices_to_load = cArr
	}
	if len(cfg.ObjectsToLoad) > 0 {
		cArr := C.alloc_cptr_array(&cObjectsToLoad[0], C.size_t(len(cObjectsToLoad)))
		defer C.free_cptr_array(cArr)
		cCfg.objects_to_load = cArr
	}
	if cfg.PluginDir != "" {
		cPluginDir := C.CString(cfg.PluginDir)
		defer C.free(unsafe.Pointer(cPluginDir))
		cCfg.plugin_dir = cPluginDir
	}
	if len(cfg.Workers) > 0 {
		cWorkers := make([]C.struct_dataplane_ut_worker_spec, len(cfg.Workers))
		for idx, worker := range cfg.Workers {
			cWorkers[idx] = C.struct_dataplane_ut_worker_spec{
				device_id: C.uint16_t(worker.DeviceID),
				queue_id:  C.uint16_t(worker.QueueID),
			}
		}
		cArr := C.alloc_worker_spec_array(&cWorkers[0], C.size_t(len(cWorkers)))
		defer C.free_worker_spec_array(cArr)
		cCfg.workers = cArr
	}

	if cfg.Storage != nil {
		cCfg.storage = unsafe.Pointer(unsafe.SliceData(cfg.Storage))
	}

	ptr := C.dataplane_ut_new(&cCfg)
	if ptr == nil {
		return nil, fmt.Errorf("failed to create dataplane harness: dataplane_ut_new returned NULL")
	}
	return &Harness{
		ptr:                ptr,
		deviceCount:        deviceCount,
		workerCount:        int(cfg.WorkerCount),
		reclaimLostPackets: cfg.ReclaimLostPackets,
		dpMemory:           cfg.DPMemory,
		storageSize:        storageSize,
	}, nil
}

// GenerationSize is the size of a configuration generation.
const GenerationSize = C.sizeof_struct_cp_config_gen

// Free tears down the harness.
func (m *Harness) Free() {
	C.dataplane_ut_free(m.ptr)
	m.ptr = nil
}

// OutstandingMbufs returns mock-mempool allocations not yet reclaimed.
func (m *Harness) OutstandingMbufs() uint64 {
	return uint64(C.dataplane_ut_mempool_outstanding(m.ptr))
}

// LeakMbuf takes an mbuf of the harness pool and never puts it back.
//
// A fault-injection hook for tests of what checks the outstanding mbufs.
func (m *Harness) LeakMbuf() error {
	if C.dataplane_ut_alloc_mbuf(m.ptr) == nil {
		return fmt.Errorf("the mbuf pool is empty: %w", syscall.ENOMEM)
	}
	return nil
}

// Deliver hands the generation at the offset of the harness storage to the
// workers under the round lock, as the publication of a dataplane without
// workers of its own does.
//
// The commit handlers run and every worker holds its context of the
// generation on return. The generation must lie in the control-plane zone.
func (m *Harness) Deliver(offset uint64) error {
	size := uint64(C.sizeof_struct_cp_config_gen)
	if offset < m.dpMemory || m.storageSize < size || offset > m.storageSize-size {
		return fmt.Errorf("%w: generation offset %#x lies outside the control-plane zone", ErrInvalidArgument, offset)
	}
	// The instance starts with its dataplane zone.
	base := unsafe.Pointer(C.dataplane_ut_shm(m.ptr).base)
	C.dp_config_wait_for_gen((*C.struct_dp_config)(base), (*C.struct_cp_config_gen)(unsafe.Add(base, offset)))
	return nil
}

// holdRoundLock takes the harness round lock.
//
// Test support mirroring a round in flight: a concurrent install must
// wait for the same lock before it may retire the old contexts. Every
// hold must pair with exactly one release.
func (m *Harness) holdRoundLock() {
	C.dataplane_ut_round_lock_acquire(m.ptr)
}

// releaseRoundLock drops the harness round lock taken by holdRoundLock.
func (m *Harness) releaseRoundLock() {
	C.dataplane_ut_round_lock_release(m.ptr)
}

// validateWorkerIdx bounds a worker index against the registered
// topology, so a caller cannot silently inspect the wrong worker.
func (m *Harness) validateWorkerIdx(worker int) error {
	if worker < 0 || worker >= m.workerCount {
		return fmt.Errorf(
			"worker %d exceeds topology worker count %d",
			worker,
			m.workerCount,
		)
	}
	return nil
}

// ProbePrepare overrides the prepared buffer size and the context
// commit hook a loaded module type declared: the hook becomes a recording
// one, or none without record.
//
// The generations published from then on give each context of the type a
// buffer of the size; the recording hook's calls are read with
// PrepareCalls. An error is returned when the dataplane loaded no module
// type of the name.
func (m *Harness) ProbePrepare(module string, preparedSize uint64, record bool) error {
	cModule := C.CString(module)
	defer C.free(unsafe.Pointer(cModule))
	cRecord := C.int(0)
	if record {
		cRecord = 1
	}
	if C.dataplane_ut_module_prepare_probe(m.ptr, cModule, C.uint64_t(preparedSize), cRecord) != 0 {
		return fmt.Errorf("%w: no module type %q is loaded", ErrInvalidArgument, module)
	}
	return nil
}

// PrepareCalls returns the calls of the prepare probe's recording hook in
// this harness, in call order, as offsets of the harness storage.
//
// An error is returned when the probes' log lost a call.
func (m *Harness) PrepareCalls() ([]helperproto.PrepareCall, error) {
	calls, err := m.probeCalls(C.DATAPLANE_UT_PROBE_PREPARE)
	out := make([]helperproto.PrepareCall, len(calls))
	for idx, call := range calls {
		out[idx] = helperproto.PrepareCall{
			ModuleEctx: uint64(call.module_ectx),
			Module:     uint64(call.cp_module),
			Buffer:     uint64(call.buffer),
		}
	}
	return out, err
}

// ProbeHandler replaces the packet handler a loaded module type declared
// with one that passes every packet on and logs each call, read with
// HandlerCalls.
//
// The generations published from then on run it. An error is returned
// when the dataplane loaded no module type of the name.
func (m *Harness) ProbeHandler(module string) error {
	cModule := C.CString(module)
	defer C.free(unsafe.Pointer(cModule))
	if C.dataplane_ut_module_handler_probe(m.ptr, cModule) != 0 {
		return fmt.Errorf("%w: no module type %q is loaded", ErrInvalidArgument, module)
	}
	return nil
}

// ProbeStalledHandler replaces the packet handler a loaded module type
// declared with one that holds every packet back on its input.
//
// Each call is logged as ProbeHandler does, and the generations published
// from then on run it, so a suite can show what a caller makes of input a
// handler does not consume. An error is returned when the dataplane loaded
// no module type of the name.
func (m *Harness) ProbeStalledHandler(module string) error {
	cModule := C.CString(module)
	defer C.free(unsafe.Pointer(cModule))
	if C.dataplane_ut_module_handler_stall_probe(m.ptr, cModule) != 0 {
		return fmt.Errorf("%w: no module type %q is loaded", ErrInvalidArgument, module)
	}
	return nil
}

// HandlerCall is one call of a probed handler: the device entry the
// generation context named as executing, zero when it named none, and the
// module context the handler ran in, as offsets of the harness storage.
type HandlerCall struct {
	Entry      uint64
	ModuleEctx uint64
}

// HandlerCalls returns the calls of the probed handlers in this harness,
// in call order.
//
// An error is returned when the probes' log lost a call.
func (m *Harness) HandlerCalls() ([]HandlerCall, error) {
	calls, err := m.probeCalls(C.DATAPLANE_UT_PROBE_HANDLER)
	out := make([]HandlerCall, len(calls))
	for idx, call := range calls {
		out[idx] = HandlerCall{Entry: uint64(call.entry), ModuleEctx: uint64(call.module_ectx)}
	}
	return out, err
}

// probeCalls returns the logged calls of the probes' hook in this harness,
// in call order.
func (m *Harness) probeCalls(hook C.uint64_t) ([]C.struct_dataplane_ut_probe_call, error) {
	var calls [C.DATAPLANE_UT_PROBE_LOG_SIZE]C.struct_dataplane_ut_probe_call
	count := C.dataplane_ut_probe_calls(m.ptr, &calls[0], C.size_t(len(calls)))
	if count < 0 {
		return nil, errors.New("the probes' log lost a call")
	}
	var out []C.struct_dataplane_ut_probe_call
	for _, call := range calls[:count] {
		if call.hook == hook {
			out = append(out, call)
		}
	}
	return out, nil
}

// Offset returns the offset in the harness storage of an address in it,
// as the probes report addresses.
func (m *Harness) Offset(address unsafe.Pointer) uint64 {
	return uint64(uintptr(address) - uintptr(unsafe.Pointer(unsafe.SliceData(m.storage()))))
}

// Reassign runs the assignment pass of the published generation again,
// under the round lock, as its delivery ran it.
//
// An error is returned when no generation is published.
func (m *Harness) Reassign() error {
	if C.dataplane_ut_reassign(m.ptr) != 0 {
		return errors.New("no generation is published")
	}
	return nil
}

// storage returns the whole storage of the harness.
func (m *Harness) storage() []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(C.dataplane_ut_shm(m.ptr).base)), m.storageSize)
}

// InstallEmptyPipeline installs one named empty pipeline, forcing a
// generation switch that completes synchronously: on return every worker
// holds the newly published generation's execution context.
func (m *Harness) InstallEmptyPipeline(name string) error {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	rc := C.dataplane_ut_install_empty_pipeline(m.ptr, cName)
	if rc != 0 {
		return fmt.Errorf("failed to install empty pipeline %q: rc=%d", name, int(rc))
	}
	return nil
}

// WorkerExecutionContext returns the execution context currently assigned
// to the given worker, zero when none is assigned.
//
// An error is returned when the worker index is outside the topology,
// distinguishing a missing context from an invalid worker.
func (m *Harness) WorkerExecutionContext(workerIdx int) (uintptr, error) {
	if err := m.validateWorkerIdx(workerIdx); err != nil {
		return 0, err
	}
	return uintptr(C.dataplane_ut_worker_ectx(m.ptr, C.size_t(workerIdx))), nil
}

// PublishedExecutionContext returns the per-worker execution context of
// the currently published generation, zero when none is published.
//
// An error is returned when the worker index is outside the topology,
// distinguishing a missing context from an invalid worker.
func (m *Harness) PublishedExecutionContext(workerIdx int) (uintptr, error) {
	if err := m.validateWorkerIdx(workerIdx); err != nil {
		return 0, err
	}
	return uintptr(C.dataplane_ut_published_ectx(m.ptr, C.size_t(workerIdx))), nil
}

// WorkerGeneration returns the generation the given worker last
// acknowledged.
//
// An error is returned when the worker index is outside the topology.
func (m *Harness) WorkerGeneration(workerIdx int) (uint64, error) {
	if err := m.validateWorkerIdx(workerIdx); err != nil {
		return 0, err
	}
	return uint64(C.dataplane_ut_worker_gen(m.ptr, C.size_t(workerIdx))), nil
}

// PublishedGeneration returns the generation number of the currently
// published generation, zero when no generation was published.
func (m *Harness) PublishedGeneration() uint64 {
	return uint64(C.dataplane_ut_published_gen(m.ptr))
}

// SetCurrentTime installs a deterministic wall-clock value used by the next
// worker round.
func (m *Harness) SetCurrentTime(t time.Time) {
	C.dataplane_ut_set_time_ns(m.ptr, C.uint64_t(t.UnixNano()))
}

// FrameResult holds the whole bytes of every packet a round put out and
// dropped.
type FrameResult struct {
	Output [][]byte
	Drop   [][]byte
}

// HandleFramesOnDevice runs one round of frames on a worker, all received
// on one device, in mbufs of the harness pool.
//
// A frame the round neither puts out nor drops stays allocated from the
// pool, so the harness counts it among its outstanding mbufs. A frame that
// does not fit an mbuf or does not parse fails the round before it runs.
func (m *Harness) HandleFramesOnDevice(
	worker int,
	deviceID uint16,
	frames ...[]byte,
) (*FrameResult, error) {
	if err := m.validateWorkerIdx(worker); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	// One spare device keeps the first address valid for no frames.
	devices, err := m.packetDevices(slices.Repeat([]uint16{deviceID}, len(frames)+1), len(frames)+1)
	if err != nil {
		return nil, err
	}
	pinner := runtime.Pinner{}
	defer pinner.Unpin()
	round := frameSet(&pinner, frames, devices)
	var result C.struct_dataplane_ut_round_result
	rc := C.dataplane_ut_run_frames(m.ptr, C.size_t(worker), &round, &result)
	// The lists point into the result, which C reads again to free them.
	pinner.Pin(&result)
	defer C.dataplane_ut_round_result_free(&result)
	if err := frameBuildError(rc, &round, frames); err != nil {
		return nil, err
	}

	return &FrameResult{Output: frameBytes(&result.output), Drop: frameBytes(&result.drop)}, nil
}

// RunModule runs the packet handler of one published module once on a
// worker, with the pipeline left out.
//
// The module is named by the address of its configuration, as its native
// builder returns it. The handler runs under the first device entry whose
// chain carries the module and sees that entry for the call. The packets
// it lets through or routes into a device are the output and the ones it
// drops or leaves unconsumed the drops; no device entry keeps a packet,
// and none of the accounting a chain fills advances. A module no active
// chain carries, a nil address included, fails with ENOENT after the
// frames are freed, and a frame that does not fit an mbuf or does not
// parse fails the call before it runs. A call whose frames were built
// prepares a round, so it ends an open stage sequence as a round does; a
// failed frame leaves the sequence open.
func (m *Harness) RunModule(worker int, module unsafe.Pointer, frames ...[]byte) (*FrameResult, error) {
	if err := m.validateWorkerIdx(worker); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	// One spare device keeps the first address valid for no frames.
	devices := make([]uint16, len(frames)+1)
	pinner := runtime.Pinner{}
	defer pinner.Unpin()
	round := frameSet(&pinner, frames, devices)
	var result C.struct_dataplane_ut_round_result
	rc := C.dataplane_ut_run_module_frames(m.ptr, C.size_t(worker), (*C.struct_cp_module)(module), &round, &result)
	// The lists point into the result, which C reads again to free them.
	pinner.Pin(&result)
	defer C.dataplane_ut_round_result_free(&result)
	if rc == -C.ENOENT {
		return nil, fmt.Errorf("no active chain carries the module on worker %d: %w", worker, syscall.ENOENT)
	}
	if err := frameBuildError(rc, &round, frames); err != nil {
		return nil, err
	}

	return &FrameResult{Output: frameBytes(&result.output), Drop: frameBytes(&result.drop)}, nil
}

// frameBuildError maps the failure of a call that built frames to its
// error, nil when they were built.
//
// The frame that could not become a packet names itself.
func frameBuildError(rc C.int, round *C.struct_dataplane_ut_frames, frames [][]byte) error {
	failed := round.failed
	switch rc {
	case 0:
		return nil
	case -C.ENOMEM:
		return fmt.Errorf("frame %d: the mbuf pool is empty: %w", failed, syscall.ENOMEM)
	case -C.EMSGSIZE:
		return fmt.Errorf("frame %d of %d bytes does not fit an mbuf: %w", failed, len(frames[failed]), syscall.EMSGSIZE)
	case -C.EINVAL:
		return fmt.Errorf("frame %d does not parse: %w", failed, syscall.EINVAL)
	default:
		return fmt.Errorf("frame %d: %w", failed, syscall.Errno(-rc))
	}
}

// frameSet lays the frames out for C back to back, each received on the
// device of its index, pinning what C reads.
//
// The devices hold one id more than the frames, which keeps the first
// address valid for no frames.
func frameSet(pinner *runtime.Pinner, frames [][]byte, devices []uint16) C.struct_dataplane_ut_frames {
	lens := make([]C.uint32_t, len(frames)+1)
	for idx, frame := range frames {
		lens[idx] = C.uint32_t(len(frame))
	}
	data := append(bytes.Join(frames, nil), 0)
	pinner.Pin(&data[0])
	pinner.Pin(&lens[0])
	pinner.Pin(&devices[0])
	return C.struct_dataplane_ut_frames{
		data:    (*C.uint8_t)(&data[0]),
		lens:    &lens[0],
		devices: (*C.uint16_t)(&devices[0]),
		count:   C.uint32_t(len(frames)),
	}
}

// frameBytes copies the whole bytes of every packet of a list.
func frameBytes(list *C.struct_packet_list) [][]byte {
	var frames [][]byte
	for packet := list.first; packet != nil; packet = packet.next {
		frame := make([]byte, C.dataplane_ut_packet_copy(packet, nil, 0))
		if len(frame) != 0 {
			C.dataplane_ut_packet_copy(packet, (*C.uint8_t)(&frame[0]), C.size_t(len(frame)))
		}
		frames = append(frames, frame)
	}
	return frames
}

// freeLostPackets frees the packets that are on neither list.
func freeLostPackets(packets []*Packet, lists ...*PacketList) {
	listed := map[*Packet]struct{}{}
	for _, list := range lists {
		for packet := list.First(); packet != nil; packet = packet.Next() {
			listed[packet] = struct{}{}
		}
	}
	for _, packet := range packets {
		if _, ok := listed[packet]; !ok {
			packet.Free()
		}
	}
}

// SegmentedFrames preserves mbuf boundaries on the selected ingress. A
// non-nil tailroom slice selects an exact first allocation for every packet.
func (m *Harness) SegmentedFrames(worker int, deviceID uint16, tailroomEntries, headroom []uint16, packets ...[][]byte) (*RawResult, error) {
	if len(tailroomEntries) > len(packets) {
		return nil, fmt.Errorf("tailroom length %d exceeds packets length %d", len(tailroomEntries), len(packets))
	}
	// The round dispatch indexes per-device scheduling arrays by the
	// packet device id, so an id outside the registered topology would
	// corrupt memory on the C side.
	if int(deviceID) >= m.deviceCount {
		return nil, fmt.Errorf(
			"device id %d exceeds topology device count %d",
			deviceID,
			m.deviceCount,
		)
	}
	if err := m.validateWorkerIdx(worker); err != nil {
		return nil, err
	}

	pinner := runtime.Pinner{}
	defer pinner.Unpin()

	builtPackets := make([]*Packet, 0, len(packets))
	for idx := range packets {
		var pkt *Packet
		var err error
		if tailroomEntries == nil {
			pkt, err = NewPacketFromSegments(packets[idx])
		} else {
			var tailroom uint16
			if idx < len(tailroomEntries) {
				tailroom = tailroomEntries[idx]
			}
			pkt, err = NewPacketFromSegmentsWithTailroom(packets[idx], tailroom)
		}
		if err != nil {
			for _, packet := range builtPackets {
				packet.Free()
			}
			return nil, fmt.Errorf("failed to build segmented packet at index %d: %w", idx, err)
		}
		pinner.Pin(pkt)
		builtPackets = append(builtPackets, pkt)
	}

	// The slack is read here alone: only a packet just built from segments
	// has its mbuf starting an allocation, which no mbuf of the pool does.
	inputSlack := make([]uint16, len(builtPackets))
	for idx, pkt := range builtPackets {
		inputSlack[idx] = uint16(C.dataplane_ut_buffer_slack(
			(*C.struct_packet)(unsafe.Pointer(pkt)),
		))
	}

	packetList := NewPacketList(&pinner, builtPackets)
	if len(headroom) != 0 {
		rc := C.dataplane_ut_limit_headroom(
			(*C.struct_packet_list)(unsafe.Pointer(packetList)),
			(*C.uint16_t)(&headroom[0]),
			C.size_t(len(headroom)),
		)
		if rc != 0 {
			packetList.Free()
			return nil, fmt.Errorf("limit headroom: %w", syscall.Errno(-rc))
		}
	}

	pinner.Pin(m)

	devices := make([]uint16, len(packets))
	for idx := range devices {
		devices[idx] = deviceID
	}
	devicesPtr := (*C.uint16_t)(nil)
	if len(devices) > 0 {
		devicesPtr = (*C.uint16_t)(&devices[0])
		pinner.Pin(&devices[0])
	}

	var result C.struct_dataplane_ut_round_result
	C.dataplane_ut_run(
		m.ptr,
		C.size_t(worker),
		devicesPtr,
		(*C.struct_packet_list)(unsafe.Pointer(packetList)),
		&result,
	)
	defer C.dataplane_ut_round_result_free(&result)

	pinner.Pin(&result)

	output := (*PacketList)(unsafe.Pointer(&result.output))
	drop := (*PacketList)(unsafe.Pointer(&result.drop))

	if m.reclaimLostPackets {
		freeLostPackets(builtPackets, output, drop)
	}

	descriptors := func(list *PacketList) []PacketDescriptor {
		out := make([]PacketDescriptor, 0, list.Count())
		for packet := list.First(); packet != nil; packet = packet.Next() {
			cPacket := (*C.struct_packet)(unsafe.Pointer(packet))
			out = append(out, PacketDescriptor{
				NetworkOffset:   uint16(cPacket.network_header.offset),
				TransportOffset: uint16(cPacket.transport_header.offset),
				RecircRemaining: uint16(cPacket.recirc_remaining),
				Headroom:        uint16(C.dataplane_ut_headroom(cPacket)),
				Tailroom:        uint16(C.dataplane_ut_tailroom(cPacket)),
			})
		}
		return out
	}

	return &RawResult{
		Output:            headBytes(&result.output),
		Drop:              headBytes(&result.drop),
		OutputDescriptors: descriptors(output),
		DropDescriptors:   descriptors(drop),
		InputSlack:        inputSlack,
	}, nil
}

// HandlePacketFrames runs contiguous test packets with their original layout.
// A supplied hash replaces the parsed hash on the corresponding packet.
func (m *Harness) HandlePacketFrames(worker int, hashes []uint32, frames ...[]byte) (*FrameResult, error) {
	if len(hashes) > len(frames) {
		return nil, fmt.Errorf(
			"hashes length %d exceeds packets length %d",
			len(hashes),
			len(frames),
		)
	}
	// The dataplane_ut_run call indexes ut->dp_config->workers[worker] directly.
	// An index outside the registered topology would corrupt C memory.
	if worker < 0 || worker >= m.workerCount {
		return nil, fmt.Errorf(
			"worker %d exceeds topology worker count %d",
			worker,
			m.workerCount,
		)
	}

	pinner := runtime.Pinner{}
	defer pinner.Unpin()

	packetList, err := newFrameList(&pinner, frames)
	if err != nil {
		return nil, fmt.Errorf("failed to build packet list: %w", err)
	}

	if len(hashes) > 0 {
		pinner.Pin(&hashes[0])
		C.dataplane_ut_set_hashes(
			(*C.struct_packet_list)(unsafe.Pointer(packetList)),
			(*C.uint32_t)(unsafe.Pointer(&hashes[0])),
			C.size_t(len(hashes)),
		)
	}

	pinner.Pin(m)

	devices := make([]uint16, len(frames))
	devicesPtr := (*C.uint16_t)(nil)
	if len(devices) > 0 {
		devicesPtr = (*C.uint16_t)(&devices[0])
		pinner.Pin(&devices[0])
	}

	var result C.struct_dataplane_ut_round_result
	C.dataplane_ut_run(
		m.ptr,
		C.size_t(worker),
		devicesPtr,
		(*C.struct_packet_list)(unsafe.Pointer(packetList)),
		&result,
	)
	defer C.dataplane_ut_round_result_free(&result)

	pinner.Pin(&result)

	return &FrameResult{
		Output: frameBytes(&result.output),
		Drop:   frameBytes(&result.drop),
	}, nil
}

func headBytes(list *C.struct_packet_list) [][]byte {
	var frames [][]byte
	for packet := list.first; packet != nil; packet = packet.next {
		frames = append(frames, bytes.Clone((*Packet)(packet).Data()))
	}
	return frames
}

// BuildOptimized reports whether the linked dataplane is suitable for timing.
func BuildOptimized() bool {
	return C.dataplane_ut_build_optimized() != 0
}

type benchConfig helperproto.BenchConfig

// reset returns what the rounds of the run put back into every packet.
func (m benchConfig) reset() C.int {
	reset := C.int(0)
	if m.ResetPayload {
		reset |= C.DATAPLANE_UT_RESET_PAYLOAD
	}
	if m.ResetGeometry {
		reset |= C.DATAPLANE_UT_RESET_GEOMETRY
	}
	return reset
}

// packetDevices returns the executing device id of each of count
// packets: the ids given, then device 0.
//
// The round dispatch indexes per-device scheduling arrays by the packet
// device id, so an id outside the registered topology, which would corrupt
// memory on the C side, is refused.
func (m *Harness) packetDevices(ids []uint16, count int) ([]uint16, error) {
	for idx, deviceID := range ids {
		if int(deviceID) >= m.deviceCount {
			return nil, fmt.Errorf(
				"%w: device id %d at packet %d exceeds topology device count %d",
				ErrInvalidArgument, deviceID, idx, m.deviceCount,
			)
		}
	}
	devices := make([]uint16, count)
	copy(devices, ids)
	return devices, nil
}

// MeasureRounds times the worker loop after building the fixed batch.
func (m *Harness) MeasureRounds(rounds uint64, frames [][]byte, options benchConfig) (time.Duration, error) {
	batch, err := m.newBenchBatch(frames, options)
	if err != nil {
		return 0, err
	}
	defer batch.Free()
	start := time.Now()
	if len(frames) != 0 {
		err = batch.run(rounds)
	}
	return time.Since(start), err
}

// RunRounds returns the pooled frames after recycling, including on failure.
func (m *Harness) RunRounds(rounds uint64, frames [][]byte, options benchConfig) ([][]byte, error) {
	// One spare device keeps the first address valid for no frames.
	devices, err := m.packetDevices(options.DeviceIDs, len(frames)+1)
	if err != nil {
		return nil, err
	}
	pinner := runtime.Pinner{}
	defer pinner.Unpin()
	set := frameSet(&pinner, frames, devices)
	var held C.struct_dataplane_ut_round_result
	rc := C.dataplane_ut_run_frame_rounds(m.ptr, &set, C.uint64_t(rounds), options.reset(), &held)
	// The lists point into the result, which C reads again to free them.
	pinner.Pin(&held)
	defer C.dataplane_ut_round_result_free(&held)

	returned := frameBytes(&held.output)
	if rc != 0 {
		return returned, fmt.Errorf("run %d rounds: %w", rounds, syscall.Errno(-rc))
	}
	return returned, nil
}

// toCStringArray converts a Go string slice to a slice of *C.char values and
// returns a cleanup function that frees each element.
func toCStringArray(ss []string) ([]*C.char, func()) {
	out := make([]*C.char, len(ss))
	for idx, s := range ss {
		out[idx] = C.CString(s)
	}
	free := func() {
		for idx := range out {
			C.free(unsafe.Pointer(out[idx]))
		}
	}
	return out, free
}
