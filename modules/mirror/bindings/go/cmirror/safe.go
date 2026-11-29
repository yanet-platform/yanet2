package cmirror

//#include "modules/mirror/api/controlplane.h"
import "C"

import (
	"runtime"
	"unsafe"

	cfilter "github.com/yanet-platform/yanet2/bindings/go/filter"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorshm"
)

// modeToC returns the C mode of a mirroring direction, none for an unknown
// one.
func modeToC(mode mirrorshm.MirrorMode) C.uint8_t {
	switch mode {
	case mirrorshm.ModeIn:
		return C.MIRROR_MODE_IN
	case mirrorshm.ModeOut:
		return C.MIRROR_MODE_OUT
	default:
		return C.MIRROR_MODE_NONE
	}
}

// Update compiles the given rules into C structures and pushes them into
// shared memory.
func (m *ModuleConfig) Update(rules []mirrorshm.MirrorRule) error {
	pinner := &runtime.Pinner{}
	defer pinner.Unpin()

	cRules := make([]C.struct_mirror_rule, len(rules))
	for idx := range rules {
		cRules[idx] = cBuild(&rules[idx], pinner)
	}

	var cRulesPtr *C.struct_mirror_rule
	if len(cRules) > 0 {
		cRulesPtr = &cRules[0]
	}

	return m.update(cRulesPtr, C.uint32_t(len(cRules)))
}

// cBuild returns the C rule of a rule, its lists pinned for the update.
func cBuild(rule *mirrorshm.MirrorRule, pinner *runtime.Pinner) C.struct_mirror_rule {
	cRule := C.struct_mirror_rule{}

	target := unsafe.Slice((*byte)(unsafe.Pointer(&cRule.target[0])), C.CP_DEVICE_NAME_LEN)
	copy(target, rule.Target)

	counter := unsafe.Slice((*byte)(unsafe.Pointer(&cRule.counter[0])), C.COUNTER_NAME_LEN)
	copy(counter, rule.Counter)

	cRule.mode = modeToC(rule.Mode)

	cfilter.CBuildDevices(&cRule.devices, rule.Devices, pinner)
	cfilter.CBuildVlanLineRanges(&cRule.vlan_ranges, rule.VlanRanges, pinner)
	cfilter.CBuildNet4s(&cRule.src_net4s, rule.Src4s, pinner)
	cfilter.CBuildNet4s(&cRule.dst_net4s, rule.Dst4s, pinner)
	cfilter.CBuildNet6s(&cRule.src_net6s, rule.Src6s, pinner)
	cfilter.CBuildNet6s(&cRule.dst_net6s, rule.Dst6s, pinner)

	return cRule
}
