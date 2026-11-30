package ffi

//#cgo CFLAGS: -I../../
//
//#include "api/agent.h"
//#include "api/config.h"
//#include "lib/controlplane/config/defines.h"
//#include "devices/plain/api/controlplane.h"
//#include "devices/vlan/api/controlplane.h"
//
//#define _GNU_SOURCE
//#include "api/agent.h"
//#include "lib/controlplane/agent/agent.h"
import "C"

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// ModuleConfig is a Go wrapper around a C cp_module pointer, representing a
// module's shared memory configuration.
//
// Each module package creates its own typed wrapper embedding ModuleConfig,
// using unsafe.Pointer as a bridge between CGo contexts of different packages.
type ModuleConfig struct {
	ptr *C.struct_cp_module
}

// NewModuleConfig wraps a raw C pointer into a ModuleConfig.
//
// The pointer must originate from a module-specific C constructor that returns
// a valid cp_module pointer.
// The caller is responsible for ensuring the pointer's validity and lifetime.
func NewModuleConfig(ptr unsafe.Pointer) ModuleConfig {
	return ModuleConfig{
		ptr: (*C.struct_cp_module)(ptr),
	}
}

// AsRawPtr returns the underlying C pointer as unsafe.Pointer for passing
// across CGo package boundaries.
func (m ModuleConfig) AsRawPtr() unsafe.Pointer {
	return unsafe.Pointer(m.ptr)
}

// Free destroys the module config through the typed free the module
// supplies and forgets the pointer once it is gone.
//
// The typed free succeeds only once no live generation references the
// config. A refused attempt reports ErrStillReferenced, releases the error
// chain it allocated and leaves the handle usable, so the owner can retry
// once the generations holding it drain. Repeated calls after a success
// are no-ops reporting nil. The handle to free is the binding's own, not
// a copy handed out for publishing, which would keep the original live
// after the object is gone.
func (m *ModuleConfig) Free(
	free func(ptr unsafe.Pointer) (rc int, cErr unsafe.Pointer, errno error),
) error {
	if m.ptr == nil {
		return nil
	}

	rc, cErr, errno := free(unsafe.Pointer(m.ptr))
	if rc == 0 {
		m.ptr = nil
		return nil
	}
	if errors.Is(errno, syscall.EAGAIN) {
		cerrors.Free(cErr)
		return ErrStillReferenced
	}

	return fmt.Errorf("failed to free module config: %w", freeFailure(cErr, errno))
}

// ShmDeviceConfig is a Go wrapper around a C cp_device pointer, representing
// a device's shared memory configuration.
//
// Device packages (plain, vlan) create their own typed wrappers embedding
// ShmDeviceConfig.
type ShmDeviceConfig struct {
	ptr *C.struct_cp_device
}

// NewShmDeviceConfig wraps a raw C pointer into a ShmDeviceConfig.
//
// The pointer must originate from a device-specific C constructor (e.g.
// cp_device_plain_new).
// The caller is responsible for ensuring the pointer's validity and lifetime.
func NewShmDeviceConfig(ptr unsafe.Pointer) ShmDeviceConfig {
	return ShmDeviceConfig{
		ptr: (*C.struct_cp_device)(ptr),
	}
}

// AsRawPtr returns the underlying C pointer as unsafe.Pointer for passing
// across CGo package boundaries.
func (m ShmDeviceConfig) AsRawPtr() unsafe.Pointer {
	return unsafe.Pointer(m.ptr)
}

// Free destroys the device config through the typed free the device
// supplies and forgets the pointer once it is gone.
//
// The refusal contract is the one of a module config's free.
func (m *ShmDeviceConfig) Free(
	free func(ptr unsafe.Pointer) (rc int, cErr unsafe.Pointer, errno error),
) error {
	if m.ptr == nil {
		return nil
	}

	rc, cErr, errno := free(unsafe.Pointer(m.ptr))
	if rc == 0 {
		m.ptr = nil
		return nil
	}
	if errors.Is(errno, syscall.EAGAIN) {
		cerrors.Free(cErr)
		return ErrStillReferenced
	}

	return fmt.Errorf("failed to free device config: %w", freeFailure(cErr, errno))
}

// freeFailure reads the C error of a failed free, falling back to the
// errno when the free reported none.
func freeFailure(cErr unsafe.Pointer, errno error) error {
	if err := cerrors.FromC(cErr); err != nil {
		return err
	}
	return errno
}

// MaxDeviceNameLen is the size of the C-side device name buffer, including
// the terminating NUL.
//
// The largest usable name is one byte shorter than this bound.
const MaxDeviceNameLen = C.CP_DEVICE_NAME_LEN

// MaxAgentNameLen is the size of the C-side agent name buffer, including the
// terminating NUL.
const MaxAgentNameLen = C.AGENT_NAME_LEN

// AgentSizeAlignment is the C allocator's extension-size granularity.
const AgentSizeAlignment = C.MEMORY_BLOCK_ALLOCATOR_MIN_SIZE

// MaxPipelineNameLen is the size of the C-side pipeline name buffer, including
// the terminating NUL.
const MaxPipelineNameLen = C.CP_PIPELINE_NAME_LEN

// MaxFunctionNameLen is the size of the C-side function name buffer, including
// the terminating NUL.
const MaxFunctionNameLen = C.CP_FUNCTION_NAME_LEN

// MaxChainNameLen is the size of the C-side chain name buffer, including the
// terminating NUL.
const MaxChainNameLen = C.CP_CHAIN_NAME_LEN

// MaxModuleTypeLen is the size of the C-side module type buffer, including
// the terminating NUL.
const MaxModuleTypeLen = C.CP_MODULE_TYPE_LEN

// MaxObjectNameLen is the size of the C-side object name buffer, including
// the terminating NUL.
//
// The largest usable name is one byte shorter than this bound.
const MaxObjectNameLen = C.CP_OBJECT_NAME_LEN

// MaxModuleNameLen is the size of the C-side module config name buffer,
// including the terminating NUL.
const MaxModuleNameLen = C.CP_MODULE_NAME_LEN

// ValidateDeviceName rejects a name the C-side fixed-size device name
// buffer cannot round-trip: one with a NUL byte, or one that does not fit.
func ValidateDeviceName(name string) error {
	if strings.ContainsRune(name, 0) {
		return fmt.Errorf("name contains a NUL byte")
	}
	if len(name) > MaxDeviceNameLen-1 {
		return fmt.Errorf("name is %d bytes, exceeds the %d-byte limit", len(name), MaxDeviceNameLen-1)
	}
	return nil
}

type Agent struct {
	name string
	ptr  *C.struct_agent
	// shm is the mapping the agent was attached through, serving the
	// dataplane instance of the index.
	shm         *SharedMemory
	instanceIdx uint32
}

// NativeInstance returns the native view of the dataplane instance the
// agent serves, read through the mapping it was attached through, for
// the native control plane to pin generations of.
//
// The view stays valid while that mapping is attached.
func (m *Agent) NativeInstance() (*zone.Instance, error) {
	storage, err := m.shm.Storage()
	if err != nil {
		return nil, fmt.Errorf("failed to read the storage of agent %q: %w", m.name, err)
	}
	if int(m.instanceIdx) >= len(storage.Instances) {
		return nil, fmt.Errorf("agent %q serves instance %d, the storage holds %d", m.name, m.instanceIdx, len(storage.Instances))
	}
	return storage.Instances[m.instanceIdx], nil
}

// BlockAllocatorFreeSize returns the total free memory in the agent's block
// allocator.
func (m *Agent) BlockAllocatorFreeSize() uint64 {
	return uint64(C.block_allocator_free_size(&m.ptr.block_allocator))
}

func (m *Agent) Close() error {
	if _, err := C.agent_detach(m.ptr); err != nil {
		return fmt.Errorf("failed to close agent %q: %w", m.name, err)
	}
	return nil
}

func (m *Agent) CleanUp() error {
	_, err := C.agent_destroy(m.ptr)
	return err
}

func (m *Agent) AsRawPtr() unsafe.Pointer {
	return unsafe.Pointer(m.ptr)
}

func (m *Agent) UpdateModules(modules []ModuleConfig) error {
	if len(modules) == 0 {
		return fmt.Errorf("no modules provided")
	}

	configs := make([]*C.struct_cp_module, len(modules))
	for i, module := range modules {
		if module.ptr == nil {
			return fmt.Errorf("module config at index %d is nil", i)
		}
		configs[i] = (*C.struct_cp_module)(module.AsRawPtr())
	}

	if len(configs) == 0 {
		return fmt.Errorf("no module configs to update")
	}

	var cErr *C.yanet_error
	rc := C.agent_update_modules(
		(*C.struct_agent)(m.AsRawPtr()),
		C.size_t(len(modules)),
		&configs[0],
		&cErr,
	)
	if rc != 0 {
		return fmt.Errorf("failed to update modules: %w", cerrors.FromC(unsafe.Pointer(cErr)))
	}

	return nil
}

// Extend grows the agent's shared memory by the given size.
//
// An agent that draws memory straight from the controlplane pool cannot be
// grown.
func (m *Agent) Extend(size datasize.ByteSize) error {
	var cErr *C.yanet_error
	rc := C.agent_extend(m.ptr, C.uint64_t(size), &cErr)
	if rc != 0 {
		return fmt.Errorf(
			"failed to extend agent %q by %s: %w",
			m.name,
			size,
			cerrors.FromC(unsafe.Pointer(cErr)),
		)
	}

	return nil
}

// MemoryLimit reports the shared memory currently reserved for the agent.
func (m *Agent) MemoryLimit() datasize.ByteSize {
	return datasize.ByteSize(C.agent_memory_limit(m.ptr))
}

func (m *Agent) DPConfig() *DPConfig {
	return &DPConfig{
		ptr: C.agent_dp_config(m.ptr),
	}
}

func (m *Agent) UpdateFunction(functionConfig FunctionConfig) error {
	function, err := newFunctionConfig(functionConfig)
	if err != nil {
		return fmt.Errorf("failed to create pipeline config: %w", err)
	}
	defer function.Free()

	functions := make([]*C.struct_cp_function_config, 1)
	functions[0] = function.AsRawPtr()

	var cErr *C.yanet_error
	rc := C.agent_update_functions(
		m.ptr,
		1,
		&functions[0],
		&cErr,
	)
	if rc != 0 {
		return fmt.Errorf("failed to update functions: %w", cerrors.FromC(unsafe.Pointer(cErr)))
	}

	return nil
}

func (m *Agent) UpdatePipeline(pipelineConfig PipelineConfig) error {
	pipelines := make([]*C.struct_cp_pipeline_config, 0, 1)

	pipeline, err := newPipelineConfig(pipelineConfig)
	if err != nil {
		return fmt.Errorf("failed to create pipeline config: %w", err)
	}
	defer pipeline.Free()

	pipelines = append(pipelines, pipeline.AsRawPtr())

	var cErr *C.yanet_error
	rc := C.agent_update_pipelines(
		m.ptr,
		1,
		&pipelines[0],
		&cErr,
	)
	if rc != 0 {
		return fmt.Errorf("failed to update pipelines: %w", cerrors.FromC(unsafe.Pointer(cErr)))
	}

	return nil
}

// TODO: (*Agent).UpdateVlanDevices

// UpdateDevices attaches the given pipelines to the given device IDs.
func (m *Agent) UpdateDevices(devices []ShmDeviceConfig) error {
	if len(devices) == 0 {
		return nil
	}

	configs := make([]*C.struct_cp_device, len(devices))
	for i, device := range devices {
		if device.ptr == nil {
			return fmt.Errorf("device config at index %d is nil", i)
		}
		configs[i] = (*C.struct_cp_device)(device.AsRawPtr())
	}

	var cErr *C.yanet_error
	rc := C.agent_update_devices(
		(*C.struct_agent)(m.AsRawPtr()),
		C.size_t(len(devices)),
		&configs[0],
		&cErr,
	)
	if rc != 0 {
		return cerrors.FromC(unsafe.Pointer(cErr))
	}

	return nil
}

type DevicePipeline struct {
	Name   string
	Weight uint64
}

func (m *Agent) DeleteFunction(name string) error {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	var cErr *C.yanet_error
	rc := C.agent_delete_function(m.ptr, cName, &cErr)
	if rc != 0 {
		return fmt.Errorf("failed to delete function %q: %w", name, cerrors.FromC(unsafe.Pointer(cErr)))
	}

	return nil
}

func (m *Agent) DeletePipeline(name string) error {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	var cErr *C.yanet_error
	rc := C.agent_delete_pipeline(m.ptr, cName, &cErr)
	if rc != 0 {
		return fmt.Errorf("failed to delete pipeline %q: %w", name, cerrors.FromC(unsafe.Pointer(cErr)))
	}

	return nil
}

func (m *Agent) DeleteDevice(name string) error {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	var cErr *C.yanet_error
	rc := C.agent_delete_device(m.ptr, cName, &cErr)
	if rc != 0 {
		return fmt.Errorf("failed to delete device %q: %w", name, cerrors.FromC(unsafe.Pointer(cErr)))
	}

	return nil
}

func (m *Agent) DeleteModuleConfig(moduleType, configName string) error {
	cTypeName := C.CString(moduleType)
	defer C.free(unsafe.Pointer(cTypeName))

	cConfigName := C.CString(configName)
	defer C.free(unsafe.Pointer(cConfigName))

	var cErr *C.yanet_error
	result := C.agent_delete_module(
		(*C.struct_agent)(m.AsRawPtr()),
		cTypeName,
		cConfigName,
		&cErr,
	)
	if result != 0 {
		return fmt.Errorf(
			"failed to delete module config type %q name %q: %w",
			moduleType,
			configName,
			cerrors.FromC(unsafe.Pointer(cErr)),
		)
	}

	return nil
}
