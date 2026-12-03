package filter

import (
	"runtime"
	"unsafe"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
)

// CBuildDevices writes the C representation of Devices into dst.
func CBuildDevices[T any](dst *T, m filter.Devices, pinner *runtime.Pinner) {
	*dst = *(*T)(unsafe.Pointer(cBuildDevices(m, pinner)))
}

// CBuildNet4s writes the C representation of IPv4 IPNets into dst.
func CBuildNet4s[T any](dst *T, m []xnetip.Contiguous[xnetip.Network4], pinner *runtime.Pinner) {
	*dst = *(*T)(unsafe.Pointer(cBuildNet4s(m, pinner)))
}

// CBuildNet6s writes the C representation of IPv6 IPNets into dst.
func CBuildNet6s[T any](dst *T, m []xnetip.BiContiguous, pinner *runtime.Pinner) {
	*dst = *(*T)(unsafe.Pointer(cBuildNet6s(m, pinner)))
}

// CBuildPortRanges writes the C representation of PortRanges into dst.
func CBuildPortRanges[T any](dst *T, m filter.PortRanges, pinner *runtime.Pinner) {
	*dst = *(*T)(unsafe.Pointer(cBuildPortRanges(m, pinner)))
}

// CBuildProtoRanges writes the C representation of ProtoRanges into dst.
func CBuildProtoRanges[T any](dst *T, m filter.ProtoRanges, pinner *runtime.Pinner) {
	*dst = *(*T)(unsafe.Pointer(cBuildProtoRanges(m, pinner)))
}

// CBuildVlanRanges writes the C representation of VlanRanges into dst.
func CBuildVlanRanges[T any](dst *T, m filter.VlanRanges, pinner *runtime.Pinner) {
	*dst = *(*T)(unsafe.Pointer(cBuildVlanRanges(m, pinner)))
}

// CBuildVlanLineRanges writes the widened line interval view of
// VlanRanges into dst.
func CBuildVlanLineRanges[T any](dst *T, m filter.VlanRanges, pinner *runtime.Pinner) {
	*dst = *(*T)(unsafe.Pointer(cBuildVlanLineRanges(m, pinner)))
}
