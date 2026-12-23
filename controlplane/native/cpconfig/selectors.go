//go:build linux && (amd64 || arm64)

package cpconfig

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unsafe"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/classify/deviceglob"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const linkWidth = len(layout.CpModuleDevice{}.Name)

// LinkDeviceSelectors finalizes a module's match devices after its exact
// routing targets. The returned IDs feed every projection of CompileDevice.
//
// Call once with all match rules. A list is a union and an empty list
// matches all devices. With globs, only LinkDevice IDs may index targets.
func LinkDeviceSelectors(module *layout.CpModule, rules []filter.Devices) ([][]uint32, error) {
	var names []string
	indexes := map[string]int{}
	glob := false
	for _, devices := range rules {
		for _, device := range devices {
			if _, exists := indexes[device.Name]; exists || device.Name == "" {
				continue
			}
			if err := CheckDeviceName(device.Name); err != nil {
				return nil, err
			}
			indexes[device.Name] = len(names) + 1
			names = append(names, device.Name)
			glob = glob || strings.ContainsAny(device.Name, "*?[\\")
		}
	}
	// An explicit empty name refers to the fallback ID in both modes.
	ids := make([][]uint32, len(names)+1)
	ids[0] = []uint32{0}
	var domain int
	if !glob {
		for idx, name := range names {
			index, err := LinkDevice(module, name)
			if err != nil {
				return nil, err
			}
			ids[idx+1] = []uint32{uint32(index)}
		}
		domain = int(module.DeviceCount)
	} else {
		selectors, err := deviceglob.CompileDeviceSelectors(names)
		if err != nil {
			return nil, err
		}
		domain = len(selectors.Classes)
		for idx, name := range names {
			ids[idx+1] = selectors.IDs(idx)
			// Empty ID lists are wildcards in the device classifier.
			if len(ids[idx+1]) == 0 {
				return nil, fmt.Errorf("device selector %q matches no name: %w", name, deviceglob.ErrInvalidSelector)
			}
		}
		if err := storeSelectors(module, selectors); err != nil {
			return nil, err
		}
	}
	union := make([]bool, domain)
	result := make([][]uint32, len(rules))
	for idx, devices := range rules {
		if len(devices) == 1 {
			result[idx] = ids[indexes[devices[0].Name]]
			continue
		}
		for _, device := range devices {
			for _, id := range ids[indexes[device.Name]] {
				if union[id] {
					continue
				}
				union[id] = true
				result[idx] = append(result[idx], id)
			}
		}
		for _, id := range result[idx] {
			union[id] = false
		}
		slices.Sort(result[idx])
	}
	return result, nil
}

// Only slot zero may have an empty name among the unique exact links.
// A second empty name marks the footer of the selector table.
func hasSelectors(links []layout.CpModuleDevice) bool {
	return len(links) > 1 && links[len(links)-1].Name[0] == 0
}

func storeSelectors(module *layout.CpModule, selectors *deviceglob.DeviceSelectors) error {
	old := registry.Slice(module.Devices.Get(), module.DeviceCount)
	if len(old) == 0 || hasSelectors(old) {
		return fmt.Errorf("device links must be initialized and unsealed")
	}
	size := 0
	for _, pattern := range selectors.Patterns {
		size += 1 + 32*len(pattern)
	}
	count := len(old) + (size+linkWidth-1)/linkWidth + len(selectors.Classes) + 1
	context := &module.Entity.MemoryContext
	links, ok := shmalloc.AllocArray[layout.CpModuleDevice](context, uint64(count))
	if !ok {
		return fmt.Errorf("allocate device selectors: %w", errAgentMemory)
	}
	copy(links, old)
	clear(links[len(old):])
	data := unsafe.Slice(&links[len(old)].Name[0], size)
	for _, pattern := range selectors.Patterns {
		data[0] = byte(len(pattern))
		data = data[1:]
		for _, atom := range pattern {
			data = data[copy(data, atom[:]):]
		}
	}
	for idx, set := range selectors.Classes {
		links[count-1-len(selectors.Classes)+idx].Name = set
	}
	footer := links[count-1].Name[:]
	binary.LittleEndian.PutUint32(footer[1:], uint32(len(old)))
	binary.LittleEndian.PutUint16(footer[5:], uint16(len(selectors.Patterns)))
	binary.LittleEndian.PutUint16(footer[7:], uint16(len(selectors.Classes)))
	module.Devices.Set(&links[0])
	module.DeviceCount = uint64(count)
	shmalloc.FreeArray(context, old)
	return nil
}

// bindSelectors returns the routing target prefix and the class of this
// placement. Only the name and the immutable predicates participate.
func bindSelectors(links []layout.CpModuleDevice, name []byte) (uint64, uint32, error) {
	footer := links[len(links)-1].Name[:]
	targets := int(binary.LittleEndian.Uint32(footer[1:]))
	patterns := int(binary.LittleEndian.Uint16(footer[5:]))
	classes := int(binary.LittleEndian.Uint16(footer[7:]))
	end := len(links) - 1 - classes
	if targets < 1 || targets >= end || patterns == 0 || patterns > linkWidth*8 || classes == 0 {
		return 0, 0, fmt.Errorf("invalid device selector table")
	}
	data := unsafe.Slice(&links[targets].Name[0], (end-targets)*linkWidth)
	var set deviceglob.DeviceClass
	for idx := range patterns {
		if len(data) == 0 || len(data) < 1+int(data[0])*32 {
			return 0, 0, fmt.Errorf("truncated device selector")
		}
		length := int(data[0])
		pattern := unsafe.Slice((*deviceglob.DeviceAtom)(unsafe.Pointer(unsafe.SliceData(data[1:]))), length)
		if deviceglob.Pattern(pattern).Matches(name) {
			set[idx/8] |= 1 << (idx % 8)
		}
		data = data[1+length*32:]
	}
	index := sort.Search(classes, func(idx int) bool { return bytes.Compare(links[end+idx].Name[:], set[:]) >= 0 })
	if index == classes || links[end+index].Name != set {
		return 0, 0, fmt.Errorf("unknown device selector combination for %q", name)
	}
	return uint64(targets), uint32(index), nil
}
