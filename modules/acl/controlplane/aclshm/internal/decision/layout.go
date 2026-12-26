//go:build linux && (amd64 || arm64)

package decision

import (
	"fmt"
	"math"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// Each field has its own class numbering. The header indexes fields
// and graph levels separately.
const (
	Device          = int(layout.AclGraphAxisDevice)
	Protocol        = int(layout.AclGraphAxisProtocol)
	SourcePort      = int(layout.AclGraphAxisSrcPort)
	DestinationPort = int(layout.AclGraphAxisDstPort)
	Destination     = int(layout.AclGraphAxisDst)
	Source          = int(layout.AclGraphAxisSrc)
	axes            = len(layout.AclGraphHeader{}.Classes)
)

// Classes holds the number of input classes along each axis.
type Classes [axes]uint32

// The root packs three axes. Each address spans two levels.
const (
	rootLevel       = int(layout.AclGraphRoot)
	portLevel       = int(layout.AclGraphDstPort)
	destinationHigh = int(layout.AclGraphDstHigh)
	destinationLow  = int(layout.AclGraphDstLow)
	sourceHigh      = int(layout.AclGraphSrcHigh)
	sourceLow       = int(layout.AclGraphSrcLow)
	levels          = len(layout.AclGraphHeader{}.Lengths)
	pageSize        = int(layout.AclGraphPageSize)
	wordBytes       = int(unsafe.Sizeof(uint32(0)))
)

// Graph pairs the class counts with the levels compiled for those counts.
//
// The root combines device, protocol and source port. A destination port
// selects a directory of destination address pages. For each address,
// the low byte selects a slot within a page. Every offset is in words
// from the start of the next level.
type Graph struct {
	Classes Classes
	Levels  [levels][]uint32
}

func isAddress(axis int) bool {
	return axis == Destination || axis == Source
}

func (m Classes) validate() error {
	for axis, count := range m {
		limit := uint32(layout.AclGraphMaxDirectClasses)
		if isAddress(axis) {
			limit = math.MaxUint32
		}
		if count == 0 || count > limit {
			names := [axes]string{
				Device:          "device",
				Protocol:        "protocol",
				SourcePort:      "source port",
				DestinationPort: "destination port",
				Destination:     "destination address",
				Source:          "source address",
			}
			return fmt.Errorf("invalid %s class count %d", names[axis], count)
		}
	}
	return nil
}

func pageCount(classes uint32) int {
	return (int(classes) + pageSize - 1) / pageSize
}

// Each address page needs a buffer and a directory entry. Destination
// classes also index the candidate lists, including one end offset.
func (m Classes) addressWorkspaceBytes() uint64 {
	const indexBytes = uint64(unsafe.Sizeof(int(0)))
	pages := pageCount(m[Destination]) + pageCount(m[Source])
	pageBytes := uint64(pages) * uint64((pageSize+1)*wordBytes)
	offsetBytes := (uint64(m[Destination]) + 1) * indexBytes
	return pageBytes + offsetBytes
}
