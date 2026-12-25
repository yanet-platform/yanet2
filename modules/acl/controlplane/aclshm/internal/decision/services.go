//go:build linux && (amd64 || arm64)

package decision

import (
	"fmt"
	"math"
)

// BuildDestinations maps each service and destination to an answer row.
// Directory offsets in the graph refer to rows of the source level.
func (m addressRows) BuildDestinations(width int, descriptors []uint32, stride int, out *laneTables) error {
	columns := newPartition(width)
	row := make([]uint32, width)
	for idx := range m.Count() {
		m.Read(idx, row)
		columns.Refine(row)
	}
	out.Maps[Destination] = columns.Class
	width = len(columns.First)
	total := uint64(m.Count()) * uint64(width)
	if total > math.MaxUint32 {
		return fmt.Errorf("destination table of %d words exceeds 32-bit offsets", total)
	}
	if err := out.Reserve(total); err != nil {
		return err
	}
	out.DestinationWidth = uint32(width)
	out.Destinations = make([]uint32, total)
	for idx := range m.Count() {
		dst := out.Destinations[idx*width : (idx+1)*width]
		m.Project(idx, columns.First, dst)
		for column, offset := range dst {
			dst[column] = descriptors[int(offset)/stride]
		}
	}
	return nil
}

// projectAxis groups equal slices of a dense table along one axis.
// The stride is the distance between two consecutive classes on that axis.
func projectAxis(table []uint32, count uint32, stride int) partition {
	width := int(count)
	columns := newPartition(width)
	row := make([]uint32, width)
	for begin := 0; begin < len(table); begin += width * stride {
		for offset := range stride {
			for idx := range row {
				row[idx] = table[begin+offset+idx*stride]
			}
			columns.Refine(row)
			if len(columns.First) == width {
				return columns
			}
		}
	}
	return columns
}

// buildServices folds the device, protocol and both port lookups into
// a single service table. Each device has the same row layout.
//
// Selectors that cannot occur with a port pair use one entry each.
// A selector shared with TCP or UDP needs the entire port grid, whose
// first cell also handles packets without a transport header.
func (m *Graph) buildServices(portProtocols []uint32, out *laneTables) error {
	classes := m.Classes
	root := m.Levels[rootLevel]
	sourceStride := int(classes[SourcePort])
	deviceStride := int(classes[Protocol]) * sourceStride
	device := projectAxis(root, classes[Device], deviceStride)
	protocol := projectAxis(root, classes[Protocol], sourceStride)
	src := projectAxis(root, classes[SourcePort], 1)
	dst := projectAxis(m.Levels[portLevel], classes[DestinationPort], 1)

	ports := make([]bool, len(protocol.First))
	for _, selector := range portProtocols {
		ports[protocol.Class[selector]] = true
	}
	offsets := make([]uint32, len(ports))
	var width uint64
	for idx, hasPorts := range ports {
		offsets[idx] = uint32(width)
		if hasPorts {
			width += uint64(len(src.First)) * uint64(len(dst.First))
		} else {
			width++
		}
	}
	if width > math.MaxUint32/uint64(len(device.First)) {
		return fmt.Errorf("service table of %d rows by %d words exceeds 32-bit offsets", len(device.First), width)
	}
	if err := out.Reserve(width * uint64(len(device.First))); err != nil {
		return err
	}
	out.ServiceWidth = uint32(width)
	out.Services = make([]uint32, int(width)*len(device.First))
	stride := uint32(pageCount(classes[Destination]))
	at := 0
	for _, dev := range device.First {
		for idx, selector := range protocol.First {
			start := int(dev)*deviceStride + int(selector)*sourceStride
			sources, destinations := src.First, dst.First
			if !ports[idx] {
				sources, destinations = sources[:1], destinations[:1]
			}
			for _, source := range sources {
				row := root[start+int(source)]
				for _, destination := range destinations {
					offset := m.Levels[portLevel][row+destination]
					out.Services[at] = offset / stride * out.DestinationWidth
					at++
				}
			}
		}
	}

	for idx, class := range protocol.Class {
		protocol.Class[idx] = offsets[class]
	}
	for idx := range src.Class {
		src.Class[idx] *= uint32(len(dst.First))
	}
	out.Maps[Device] = device.Class
	out.Maps[Protocol] = protocol.Class
	out.Maps[SourcePort] = src.Class
	out.Maps[DestinationPort] = dst.Class
	return nil
}
