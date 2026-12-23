//go:build linux && (amd64 || arm64)

package aclshm

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
)

// Store writes one virtual slice per family. Class counts and level lengths
// precede the pages, all measured in 32-bit words.
func (m *graphPlan) Store(entity *layout.CpEntity, target *layout.ShmVmapDesc) error {
	var lengths [len(m.Graph)]uint32
	parts := [2 + len(m.Graph)][]uint32{m.Classes[:], lengths[:]}
	count := uint64(len(m.Classes) + len(lengths))
	for level, words := range m.Graph {
		lengths[level] = uint32(len(words))
		parts[2+level] = words
		count += uint64(len(words))
	}
	cells := graphWords(target)
	if err := sdk.ForEntity(entity).BuildZeroedVSlice(cells, count); err != nil {
		return err
	}
	remaining := parts[:]
	for extent := range sdk.VSliceExtents(cells) {
		remaining = copyGraphWords(extent, remaining)
	}
	return nil
}

// copyGraphWords fills one extent and returns the unwritten suffix.
// A page can cross an extent boundary.
func copyGraphWords(extent []uint32, parts [][]uint32) [][]uint32 {
	for len(extent) > 0 {
		copied := copy(extent, parts[0])
		extent = extent[copied:]
		parts[0] = parts[0][copied:]
		if len(parts[0]) == 0 {
			parts = parts[1:]
		}
	}
	return parts
}

// BuildGraph writes the leaves and the decision graph into the same
// module. The configuration owns every committed field immediately, so
// a rejected update follows the usual partial-build cleanup.
func (m *ruleset) BuildGraph(entity *layout.CpEntity, device, source, destination *classify.Stage, tables coreTables) error {
	paths := tables.Paths
	plan, err := m.planGraph(tables.Members, device, source, destination, paths.ICMPProto)
	if err != nil {
		return fmt.Errorf("%s decision graph: %w", tables.Prefix, err)
	}
	context := &entity.MemoryContext
	if err := plan.Protocol.Commit(tables.IPProto, context, tables.Prefix+":protocol"); err != nil {
		return err
	}
	if err := plan.SourcePort.Commit(&paths.Ports.SrcAttr, context, tables.Prefix+":src_port"); err != nil {
		return err
	}
	if err := plan.DestinationPort.Commit(&paths.Ports.DstAttr, context, tables.Prefix+":dst_port"); err != nil {
		return err
	}
	*tables.PlainCount = m.Plain.Count
	*paths.TCPCount = m.TCP.Count
	*paths.UDPCount = m.UDP.Count
	*paths.ICMPCount = m.ICMP.Count
	return plan.Store(entity, tables.Graph)
}
