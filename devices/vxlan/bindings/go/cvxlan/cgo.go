// Package cvxlan is the Go binding for the vxlan device.
package cvxlan

//#cgo CFLAGS: -I../../../../../ -I../../../../../lib
//
// #include "api/agent.h"
// #include "api/config.h"
// #include "devices/vxlan/api/controlplane.h"
import "C"

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"unsafe"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanshm"
)

// Pipeline is a weighted input/output pipeline assignment for the device.
type Pipeline struct {
	Name   string
	Weight uint64
}

// settingsToC builds the C settings struct and pins it for the duration of
// the call.
func settingsToC(settings vxlanshm.Settings, pinner *runtime.Pinner) (*C.struct_cp_device_vxlan_settings, error) {
	if err := settings.Check(); err != nil {
		return nil, err
	}

	// The C struct carries the addresses as network-order uint32 values;
	// reading the four wire-order address bytes as a native uint32 yields
	// exactly that representation on both endiannesses.
	srcIPBytes := settings.SrcIP.As4()
	dstIPBytes := settings.DstIP.As4()
	cSettings := &C.struct_cp_device_vxlan_settings{
		vni:      C.uint32_t(settings.VNI),
		dst_port: C.uint16_t(settings.DstPort),
		src_ip:   C.uint32_t(binary.NativeEndian.Uint32(srcIPBytes[:])),
		dst_ip:   C.uint32_t(binary.NativeEndian.Uint32(dstIPBytes[:])),
	}
	for idx := range settings.SrcMAC {
		cSettings.src_mac[idx] = C.uint8_t(settings.SrcMAC[idx])
		cSettings.dst_mac[idx] = C.uint8_t(settings.DstMAC[idx])
	}
	pinner.Pin(cSettings)

	return cSettings, nil
}

// DeviceConfig is an opaque handle to the vxlan device configuration in
// shared memory.
type DeviceConfig struct {
	ptr ffi.ShmDeviceConfig
}

// NewDeviceConfig allocates a new vxlan device configuration via the C API.
func NewDeviceConfig(
	agent *ffi.Agent,
	name string,
	input []Pipeline,
	output []Pipeline,
	settings vxlanshm.Settings,
) (*DeviceConfig, error) {
	if agent == nil {
		return nil, fmt.Errorf("agent cannot be nil")
	}

	pinner := runtime.Pinner{}
	defer pinner.Unpin()

	cSettings, err := settingsToC(settings, &pinner)
	if err != nil {
		return nil, fmt.Errorf("invalid tunnel settings: %w", err)
	}

	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	var cErr *C.struct_yanet_error
	cCfg := C.cp_device_vxlan_config_new(
		cName,
		C.uint64_t(len(input)),
		C.uint64_t(len(output)),
		cSettings,
		&cErr,
	)
	if cCfg == nil {
		return nil, fmt.Errorf(
			"failed to initialize vxlan device config: %w",
			cerrors.FromC(unsafe.Pointer(cErr)),
		)
	}
	defer C.cp_device_vxlan_config_free(cCfg)

	for idx, pipeline := range input {
		cName := C.CString(pipeline.Name)
		defer C.free(unsafe.Pointer(cName))
		if rc := C.cp_device_vxlan_config_set_input_pipeline(
			cCfg,
			C.uint64_t(idx),
			cName,
			C.uint64_t(pipeline.Weight),
		); rc != 0 {
			return nil, fmt.Errorf("failed to set input pipeline %q at index %d", pipeline.Name, idx)
		}
	}

	for idx, pipeline := range output {
		cName := C.CString(pipeline.Name)
		defer C.free(unsafe.Pointer(cName))
		if rc := C.cp_device_vxlan_config_set_output_pipeline(
			cCfg,
			C.uint64_t(idx),
			cName,
			C.uint64_t(pipeline.Weight),
		); rc != 0 {
			return nil, fmt.Errorf("failed to set output pipeline %q at index %d", pipeline.Name, idx)
		}
	}

	ptr := C.cp_device_vxlan_new((*C.struct_agent)(agent.AsRawPtr()), cCfg, &cErr)
	if ptr == nil {
		return nil, fmt.Errorf(
			"failed to create vxlan device: %w",
			cerrors.FromC(unsafe.Pointer(cErr)),
		)
	}

	return &DeviceConfig{
		ptr: ffi.NewShmDeviceConfig(unsafe.Pointer(ptr)),
	}, nil
}

// AsFFIDevice returns the underlying shared-memory device config handle.
func (m *DeviceConfig) AsFFIDevice() ffi.ShmDeviceConfig {
	return m.ptr
}

// Free destroys the device, or reports ffi.ErrStillReferenced while a
// live generation still holds it. Safe to call multiple times.
func (m *DeviceConfig) Free() error {
	return m.ptr.Free(func(ptr unsafe.Pointer) (int, unsafe.Pointer, error) {
		var cErr *C.yanet_error
		rc, errno := C.cp_device_vxlan_free((*C.struct_cp_device)(ptr), &cErr)
		return int(rc), unsafe.Pointer(cErr), errno
	})
}
