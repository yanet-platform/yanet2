package l3b

import (
	"encoding/binary"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/wlc"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Charge the replacement once, independently of module links and agent ownership.
func checkSelectorBudget(generation *zone.Generation, key string, service *pb.VirtualService) error {
	const pool = 209715200
	bindings := uint64(len(service.GetReals().GetMembers()))
	var reserved uint64
	if service.GetScheduler() != pb.Scheduler_SCHEDULER_WLC {
		reserved = 100 * bindings
	}
	for _, entry := range generation.Objects() {
		if entry.Type != acceptedType || entry.Name == key {
			continue
		}
		record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
		if record == nil {
			return status.Error(codes.Unavailable, "incomplete selector inventory")
		}
		count := uint64(record.VirtualService.RealServerCount)
		bindings += count
		if record.SampleCount == 0 {
			reserved += max(100*count, uint64(record.VirtualService.RealRing.Capacity))
		}
		if bindings > wlc.MaxBindings || reserved > pool {
			break
		}
	}
	if bindings > wlc.MaxBindings || reserved > pool {
		return status.Error(codes.ResourceExhausted, "instance selector budget exhausted")
	}
	return nil
}

// Reject an unrepresentable reservation before copying the real list.
func selectorCapacity(service *pb.VirtualService) (uint32, error) {
	cells := uint64(100)
	if service.GetScheduler() == pb.Scheduler_SCHEDULER_WLC {
		cells = wlc.CellsPerReal
	}
	count := uint64(len(service.GetReals().GetMembers()))
	if count > shmalloc.MaxSize/(4*cells) {
		return 0, status.Error(codes.ResourceExhausted, "selector exceeds maximum shared block")
	}
	return uint32(count * cells), nil
}

func selectorIdentity(real *pb.RealRef) string {
	key := real.GetKey()
	family := byte(4)
	if len(key.DestinationAddress) == 16 {
		family = 6
	}
	// Reserve the family, optional port and incarnation length with the payload.
	encoded := make([]byte, 1, 6+len(key.DestinationAddress)+len(real.Incarnation))
	encoded[0] = family
	encoded = append(encoded, key.DestinationAddress...)
	if key.Port == nil {
		encoded = append(encoded, 0)
	} else {
		encoded = binary.BigEndian.AppendUint16(append(encoded, 1), uint16(key.GetPort()))
	}
	encoded = binary.BigEndian.AppendUint16(encoded, uint16(len(real.Incarnation)))
	return string(append(encoded, real.Incarnation...))
}

// Resolve eligibility before filling the shared descriptor. Materialize the
// selector only after its contiguous storage and worker scratch are allocated.
func (m *virtualView) selectorWeights(config *objectshm.VirtualServiceConfig, result *adaptiveState) ([]string, []uint32) {
	adaptive := m.scheduler == pb.Scheduler_SCHEDULER_WLC
	var identities []string
	if adaptive {
		identities = make([]string, len(m.states))
	}
	weights := make([]uint32, len(m.states))
	for idx, position := range m.order {
		state := m.states[position]
		if adaptive {
			identities[idx] = selectorIdentity(state.Real)
		}
		if !*state.AdminEnabled || m.deadlines[position] == 0 {
			continue
		}
		config.RealServers[idx].EligibleUntilMs = m.deadlines[position]
		weights[idx] = state.ConfiguredWeight
		if adaptive {
			weights[idx] = min(weights[idx], 100)
			if result.weights != nil {
				weights[idx] = result.weights[identities[idx]]
			}
		}
	}
	return identities, weights
}

func configureSelector(previous *wlc.Selector, service *pb.VirtualService, identities []string, weights, storage []uint32) ([]uint32, *wlc.Selector, error) {
	if service.GetScheduler() == pb.Scheduler_SCHEDULER_WLC {
		next, ring, err := wlc.BuildInto(previous, identities, weights, storage)
		if err != nil {
			return nil, nil, publicationError(err)
		}
		return ring, next, nil
	}
	var total uint64
	for _, weight := range weights {
		total += uint64(weight)
	}
	if total > uint64(len(storage)) {
		return nil, nil, status.Error(codes.ResourceExhausted, "selector exceeds reservation")
	}
	if total == 0 {
		return nil, nil, nil
	}
	ring := storage[:total]
	if service.GetScheduler() != pb.Scheduler_SCHEDULER_WRR {
		position := 0
		for idx, weight := range weights {
			for range weight {
				ring[position] = uint32(idx)
				position++
			}
		}
		return ring, nil, nil
	}
	// Each weight contributes to its last weight/gcd threshold rows.
	// Count the rows first to avoid a full scan for each threshold.
	var divisor, maximum uint32
	for _, weight := range weights {
		maximum = max(maximum, weight)
		for weight != 0 {
			divisor, weight = weight, divisor%weight
		}
	}
	rows := maximum / divisor
	positions := make([]uint32, rows)
	for _, weight := range weights {
		for row := rows - weight/divisor; row < rows; row++ {
			positions[row]++
		}
	}
	var length uint32
	for idx, count := range positions {
		positions[idx], length = length, length+count
	}
	for idx, weight := range weights {
		for row := rows - weight/divisor; row < rows; row++ {
			ring[positions[row]] = uint32(idx)
			positions[row]++
		}
	}
	for offset := int(length); offset < len(ring); offset += int(length) {
		copy(ring[offset:], ring[:length])
	}
	return ring, nil, nil
}
