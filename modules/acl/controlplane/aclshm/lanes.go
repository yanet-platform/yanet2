//go:build linux && (amd64 || arm64)

package aclshm

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm/internal/decision"
)

// buildLanes writes service offsets into the input lines and returns
// the dense address maps for the network classifiers.
func (m *family) buildLanes(graph *decision.Graph, target *layout.AclGraphConfig) (addressRemap, error) {
	protocol := unsafe.Slice(m.IPProto.Line.Values.Get(), m.IPProto.Line.Size)
	var portProtocols [1 + icmpBase - tcpBase]uint32
	portProtocols[0] = protocol[ipProtoUDP]
	copy(portProtocols[1:], protocol[tcpBase:icmpBase])
	available := shmalloc.FreeSize(m.Entity.MemoryContext.BlockAllocator.Get())
	lanes, err := graph.CompileLanes(portProtocols[:], uint64(available))
	if errors.Is(err, shmalloc.ErrNoMemory) {
		return addressRemap{}, err
	}
	if err != nil {
		return addressRemap{}, fmt.Errorf("%s lanes: %w: %w", m.Prefix, ErrInvalidRule, err)
	}
	for axis, line := range [...]*layout.Vline{
		decision.Device:          &m.DeviceAttr.Line,
		decision.Protocol:        &m.IPProto.Line,
		decision.SourcePort:      &m.Ports.SrcAttr.Line,
		decision.DestinationPort: &m.Ports.DstAttr.Line,
	} {
		values := unsafe.Slice(line.Values.Get(), line.Size)
		for idx, class := range values {
			values[idx] = lanes.Maps[axis][class]
		}
	}
	if err := lanes.Commit(target, m.Entity, m.Prefix+":lanes"); err != nil {
		return addressRemap{}, err
	}
	return addressRemap{Source: lanes.Maps[decision.Source], Destination: lanes.Maps[decision.Destination]}, nil
}
