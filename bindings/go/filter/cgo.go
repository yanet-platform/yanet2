package filter

//#cgo CFLAGS: -I../../..
//#include <stdlib.h>
//#include <string.h>
//#include "common/filter_views.h"
//#include "lib/classify/rule.h"
import "C"

import (
	"runtime"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
)

// The device name bound carries the size of the C buffer: a bound that
// differs indexes outside the array and fails the build.
func _() {
	var bounds [1]struct{}
	_ = bounds[filter.MaxDeviceNameLen-C.ACL_DEVICE_NAME_LEN]
}

func buildDevice(m *filter.Device) C.struct_filter_device {
	var name [C.ACL_DEVICE_NAME_LEN]C.char

	for idx := 0; idx < len(m.Name) && idx < len(name)-1; idx++ {
		name[idx] = C.char(m.Name[idx])
	}

	return C.struct_filter_device{
		id:   0,
		name: name,
	}
}

func cBuildDevices(m filter.Devices, pinner *runtime.Pinner) *C.struct_filter_devices {
	if len(m) == 0 {
		return &C.struct_filter_devices{
			items: nil,
			count: 0,
		}
	}

	cDevices := make([]C.struct_filter_device, len(m))
	for idx, item := range m {
		cDevices[idx] = buildDevice(&item)
	}

	pinner.Pin(&cDevices[0])
	return &C.struct_filter_devices{
		items: (*C.struct_filter_device)(&cDevices[0]),
		count: C.uint32_t(len(cDevices)),
	}
}

func buildNet4(m xnetip.Contiguous[xnetip.Network4]) C.struct_net4 {
	res := C.struct_net4{
		addr: [4]C.uint8_t{0},
		mask: [4]C.uint8_t{0},
	}
	addr := m.Network().Addr().As4()
	mask := m.Network().Mask().As4()
	for idx := range 4 {
		res.addr[idx] = C.uint8_t(addr[idx])
		res.mask[idx] = C.uint8_t(mask[idx])
	}

	return res
}

func cBuildNet4s(m []xnetip.Contiguous[xnetip.Network4], pinner *runtime.Pinner) *C.struct_filter_net4s {
	if len(m) == 0 {
		return &C.struct_filter_net4s{
			items: nil,
			count: 0,
		}
	}

	cNet4s := make([]C.struct_net4, len(m))
	for idx, item := range m {
		cNet4s[idx] = buildNet4(item)
	}

	pinner.Pin(&cNet4s[0])
	return &C.struct_filter_net4s{
		items: (*C.struct_net4)(&cNet4s[0]),
		count: C.uint32_t(len(cNet4s)),
	}
}

func buildNet6(m xnetip.BiContiguous) C.struct_net6 {
	res := C.struct_net6{
		addr: [16]C.uint8_t{0},
		mask: [16]C.uint8_t{0},
	}
	addr := m.Network().Addr().As16()
	mask := m.Network().Mask().As16()
	for idx := range 16 {
		res.addr[idx] = C.uint8_t(addr[idx])
		res.mask[idx] = C.uint8_t(mask[idx])
	}

	return res
}

func cBuildNet6s(m []xnetip.BiContiguous, pinner *runtime.Pinner) *C.struct_filter_net6s {
	if len(m) == 0 {
		return &C.struct_filter_net6s{
			items: nil,
			count: 0,
		}
	}

	cNet6s := make([]C.struct_net6, len(m))
	for idx, item := range m {
		cNet6s[idx] = buildNet6(item)
	}

	pinner.Pin(&cNet6s[0])
	return &C.struct_filter_net6s{
		items: (*C.struct_net6)(&cNet6s[0]),
		count: C.uint32_t(len(cNet6s)),
	}
}

func buildPortRange(m *filter.PortRange) C.struct_filter_port_range {
	return C.struct_filter_port_range{
		from: C.uint16_t(m.From),
		to:   C.uint16_t(m.To),
	}
}

func cBuildPortRanges(m filter.PortRanges, pinner *runtime.Pinner) *C.struct_filter_port_ranges {
	if len(m) == 0 {
		return &C.struct_filter_port_ranges{
			items: nil,
			count: 0,
		}
	}

	cPortRanges := make([]C.struct_filter_port_range, len(m))
	for idx, item := range m {
		cPortRanges[idx] = buildPortRange(&item)
	}

	pinner.Pin(&cPortRanges[0])
	return &C.struct_filter_port_ranges{
		items: (*C.struct_filter_port_range)(&cPortRanges[0]),
		count: C.uint32_t(len(cPortRanges)),
	}
}

func buildProtoRange(m *filter.ProtoRange) C.struct_filter_proto_range {
	return C.struct_filter_proto_range{
		from: C.uint16_t(m.From),
		to:   C.uint16_t(m.To),
	}
}

func cBuildProtoRanges(m filter.ProtoRanges, pinner *runtime.Pinner) *C.struct_filter_proto_ranges {
	if len(m) == 0 {
		return &C.struct_filter_proto_ranges{
			items: nil,
			count: 0,
		}
	}

	cProtoRanges := make([]C.struct_filter_proto_range, len(m))
	for idx, item := range m {
		cProtoRanges[idx] = buildProtoRange(&item)
	}

	pinner.Pin(&cProtoRanges[0])
	return &C.struct_filter_proto_ranges{
		items: (*C.struct_filter_proto_range)(&cProtoRanges[0]),
		count: C.uint32_t(len(cProtoRanges)),
	}
}

func buildVlanRange(m *filter.VlanRange) C.struct_filter_vlan_range {
	return C.struct_filter_vlan_range{
		from: C.uint16_t(m.From),
		to:   C.uint16_t(m.To),
	}
}

func cBuildVlanRanges(m filter.VlanRanges, pinner *runtime.Pinner) *C.struct_filter_vlan_ranges {
	if len(m) == 0 {
		return &C.struct_filter_vlan_ranges{
			items: nil,
			count: 0,
		}
	}

	cVlanRanges := make([]C.struct_filter_vlan_range, len(m))
	for idx, item := range m {
		cVlanRanges[idx] = buildVlanRange(&item)
	}

	pinner.Pin(&cVlanRanges[0])
	return &C.struct_filter_vlan_ranges{
		items: (*C.struct_filter_vlan_range)(&cVlanRanges[0]),
		count: C.uint32_t(len(cVlanRanges)),
	}
}

// cBuildVlanLineRanges widens the VLAN ranges into the derived line
// interval view the classification library consumes.
func cBuildVlanLineRanges(
	m filter.VlanRanges,
	pinner *runtime.Pinner,
) *C.struct_classify_line_ranges {
	if len(m) == 0 {
		return &C.struct_classify_line_ranges{}
	}

	cRanges := make([]C.struct_classify_line_range, len(m))
	for idx, r := range m {
		cRanges[idx].from = C.uint32_t(r.From)
		cRanges[idx].to = C.uint32_t(r.To)
	}

	pinner.Pin(&cRanges[0])
	return &C.struct_classify_line_ranges{
		items: (*C.struct_classify_line_range)(&cRanges[0]),
		count: C.uint32_t(len(cRanges)),
	}
}
