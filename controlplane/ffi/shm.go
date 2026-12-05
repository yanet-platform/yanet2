package ffi

//#cgo CFLAGS: -I../../
//#include "api/agent.h"
//#include "api/counter.h"
//#include "lib/controlplane/agent/agent.h"
import "C"

import (
	"fmt"
	"strings"
	"unsafe"

	"github.com/c2h5oh/datasize"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// SharedMemory represents a handle to YANET shared memory segment.
type SharedMemory struct {
	ptr *C.struct_yanet_shm
}

// NewSharedMemoryFromRaw wraps an opaque C shared-memory handle.
//
// The pointer is the process-local handle the C API hands out, not the
// segment itself; it must only be used through the C API.
func NewSharedMemoryFromRaw(ptr unsafe.Pointer) *SharedMemory {
	return &SharedMemory{ptr: (*C.struct_yanet_shm)(ptr)}
}

// AttachSharedMemory attaches to YANET shared memory segment.
//
// The first attachment installs a process-wide SIGBUS handler. A bus error
// attempts a nonblocking diagnostic to pipe/socket stderr and exits with
// status 135 without cleanup. Full streams and other stderr destinations are
// skipped; the supervisor must restart the process to attach to the new arena.
func AttachSharedMemory(path string) (*SharedMemory, error) {
	if err := installSIGBUSHandler(); err != nil {
		return nil, err
	}

	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))

	ptr, err := C.yanet_shm_attach(cPath)
	if ptr == nil {
		return nil, fmt.Errorf(
			"failed to attach to shared memory %q: %w",
			path,
			err,
		)
	}

	return &SharedMemory{ptr: ptr}, nil
}

// Detach detaches from YANET shared memory segment.
//
// Every agent attached to the segment must be closed before detaching,
// because the mapping is unmapped and a later agent operation would fault.
// The mapping length travels inside the handle, so detaching works at any
// point after a successful attach, including before the dataplane has
// written the segment header. The handle is consumed whatever the outcome,
// so a second call is a no-op.
func (m *SharedMemory) Detach() error {
	if m.ptr == nil {
		return nil
	}

	ptr := m.ptr
	m.ptr = nil
	if rc, err := C.yanet_shm_detach(ptr); rc != 0 {
		return fmt.Errorf("failed to detach shared memory: %w", err)
	}

	return nil
}

// AsRawPtr returns the opaque C shared-memory handle.
//
// The pointer is the process-local handle, not the segment itself; it must
// only be used through the C API.
func (m *SharedMemory) AsRawPtr() unsafe.Pointer {
	return unsafe.Pointer(m.ptr)
}

// Storage returns the native view of the mapped storage, for the native
// control plane to read through this mapping.
//
// The view borrows the mapping: it stays valid until Detach, and closing
// it unmaps nothing. A storage whose instances are not all ready yet is
// refused with the native reader's not-ready error.
func (m *SharedMemory) Storage() (*zone.Storage, error) {
	return zone.FromMemory(unsafe.Slice((*byte)(m.ptr.base), m.ptr.size))
}

// DPConfig gets configuration of the dataplane instance from shared memory.
func (m *SharedMemory) DPConfig(instanceIdx uint32) *DPConfig {
	ptr := C.yanet_shm_dp_config(m.ptr, C.uint32_t(instanceIdx))

	return &DPConfig{ptr: ptr}
}

// DataplaneReady reports whether the dataplane instance has finished
// initializing its shared memory.
func (m *SharedMemory) DataplaneReady(instanceIdx uint32) bool {
	return C.agent_dp_config_ready(m.ptr, C.uint32_t(instanceIdx)) != 0
}

// AgentAttach attaches a module agent to shared memory on the dataplane instance.
func (m *SharedMemory) AgentAttach(
	name string,
	instanceIdx uint32,
	size datasize.ByteSize,
) (*Agent, error) {
	if strings.IndexByte(name, 0) >= 0 {
		return nil, fmt.Errorf("failed to attach agent %q: name contains NUL byte", name)
	}

	// Acquire the first instance's publication before reading its count.
	if !m.DataplaneReady(0) {
		return nil, fmt.Errorf("failed to attach agent %q: dataplane shared memory is not ready", name)
	}

	instanceCount := uint32(C.yanet_shm_instance_count(m.ptr))
	if instanceIdx >= instanceCount {
		return nil, fmt.Errorf(
			"failed to attach agent %q: instance index %d out of range [0, %d)",
			name, instanceIdx, instanceCount,
		)
	}

	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	var cErr *C.yanet_error
	ptr := C.agent_attach(m.ptr, C.uint32_t(instanceIdx), cName, C.size_t(size), &cErr)
	if ptr == nil {
		return nil, fmt.Errorf("failed to attach agent %q: %w", name, cerrors.FromC(unsafe.Pointer(cErr)))
	}

	return &Agent{name: name, ptr: ptr, shm: m, instanceIdx: instanceIdx}, nil
}

// DPConfig represents a handle to dataplane configuration.
type DPConfig struct {
	ptr *C.struct_dp_config
}

func NewDPConfigFromRaw(ptr unsafe.Pointer) *DPConfig {
	return &DPConfig{ptr: (*C.struct_dp_config)(ptr)}
}

func (m *DPConfig) WorkerCount() uint32 {
	return uint32(C.dataplane_instance_worker_count(m.ptr))
}

func (m *DPConfig) CurrentTime() (uint64, bool) {
	var timeNS C.uint64_t
	if C.dataplane_instance_current_time(m.ptr, &timeNS) != 0 {
		return 0, false
	}

	return uint64(timeNS), true
}

// Modules returns a list of dataplane modules available.
func (m *DPConfig) Modules() []DPModule {
	ptr := C.yanet_get_dp_module_list_info(m.ptr)
	defer C.dp_module_list_info_free(ptr)

	out := make([]DPModule, ptr.module_count)
	for idx := C.uint64_t(0); idx < ptr.module_count; idx++ {
		mod := C.struct_dp_module_info{}

		rc := C.yanet_get_dp_module_info(ptr, idx, &mod)
		if rc != 0 {
			panic("FFI corruption: module index became invalid")
		}

		out[idx] = DPModule{
			name: C.GoString(&mod.name[0]),
		}
	}

	return out
}

func (m *DPConfig) CPConfigs() []CPConfig {
	cpModulesListInfo := C.yanet_get_cp_module_list_info(m.ptr)
	defer C.cp_module_list_info_free(cpModulesListInfo)

	out := make([]CPConfig, 0, cpModulesListInfo.module_count)

	for idx := C.uint64_t(0); idx < cpModulesListInfo.module_count; idx++ {
		moduleInfo := C.yanet_get_cp_module_info(cpModulesListInfo, idx)

		out = append(out, CPConfig{
			Type: C.GoString(&moduleInfo._type[0]),
			Name: C.GoString(&moduleInfo.name[0]),
			Gen:  uint64(moduleInfo.gen),
		})
	}

	return out
}

type ChainModule struct {
	Type string
	Name string
}

type Chain struct {
	Name    string
	Weight  uint64
	Modules []ChainModule
}

type Function struct {
	Name   string
	Chains []Chain
}

// Functions returns all functions configurations from the dataplane.
func (m *DPConfig) Functions() []Function {
	functionListInfo := C.yanet_get_cp_function_list_info(m.ptr)
	defer C.cp_function_list_info_free(functionListInfo)

	out := make([]Function, functionListInfo.function_count)
	for idx := C.uint64_t(0); idx < functionListInfo.function_count; idx++ {
		functionInfo := C.yanet_get_cp_function_info(functionListInfo, idx)

		chains := make([]Chain, functionInfo.chain_count)
		for idx := range functionInfo.chain_count {
			chainInfo := C.yanet_get_cp_function_chain_info(functionInfo, idx)

			modules := make([]ChainModule, chainInfo.length)
			for idx := range chainInfo.length {
				modInfo := C.yanet_get_cp_function_chain_module_info(
					chainInfo,
					idx,
				)
				modules[idx] = ChainModule{
					Type: C.GoString(&modInfo._type[0]),
					Name: C.GoString(&modInfo.name[0]),
				}
			}

			chains[idx] = Chain{
				Name:    C.GoString(&chainInfo.name[0]),
				Weight:  uint64(chainInfo.weight),
				Modules: modules,
			}
		}

		out[idx] = Function{
			Name:   C.GoString(&functionInfo.name[0]),
			Chains: chains,
		}
	}

	return out
}

// Pipelines returns all pipeline configurations from the dataplane.
func (m *DPConfig) Pipelines() []Pipeline {
	pipelineListInfo := C.yanet_get_cp_pipeline_list_info(m.ptr)
	defer C.cp_pipeline_list_info_free(pipelineListInfo)

	out := make([]Pipeline, pipelineListInfo.count)
	for idx := C.uint64_t(0); idx < pipelineListInfo.count; idx++ {
		pipelineInfo := C.yanet_get_cp_pipeline_info(pipelineListInfo, idx)

		functions := make([]string, pipelineInfo.length)
		for idx := range pipelineInfo.length {
			function := C.yanet_get_cp_pipeline_function_info_id(
				pipelineInfo,
				idx,
			)
			functions[idx] = C.GoString(&function.name[0])
		}

		out[idx] = Pipeline{
			Name:      C.GoString(&pipelineInfo.name[0]),
			Functions: functions,
		}
	}

	return out
}

// DPModule represents a dataplane module in the YANET configuration.
type DPModule struct {
	name string
}

// CPConfig represents a control plane configuration associated with a module.
type CPConfig struct {
	Type string
	Name string
	Gen  uint64
}

// Pipeline represents a dataplane packet processing pipeline configuration.
type Pipeline struct {
	// Name is the name of the pipeline.
	Name string
	// Functions is the list of functions in the pipeline
	Functions []string
}

// Name returns the name of the dataplane module.
//
// The module name uniquely identifies the module in the dataplane.
func (m *DPModule) Name() string {
	return m.name
}

// String implements the Stringer interface for DPModule.
//
// Used in "zap".
func (m DPModule) String() string {
	return m.Name()
}
