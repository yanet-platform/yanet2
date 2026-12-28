package l3b

import (
	"encoding/binary"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/wlc"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Charge the replacement once, independently of module links and agent ownership.
func checkSelectorBudget(generation *zone.Generation, key string, service *pb.VirtualServiceT) error {
	const pool = 209715200
	bindings := uint64(len(service.Reals.Members))
	var reserved uint64
	if pb.Value(service.Scheduler) != pb.SchedulerWlc {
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
func selectorCapacity(service *pb.VirtualServiceT) (uint32, error) {
	cells := uint64(100)
	if pb.Value(service.Scheduler) == pb.SchedulerWlc {
		cells = wlc.CellsPerReal
	}
	count := uint64(len(service.Reals.Members))
	if count > shmalloc.MaxSize/(4*cells) {
		return 0, status.Error(codes.ResourceExhausted, "selector exceeds maximum shared block")
	}
	return uint32(count * cells), nil
}

func selectorIdentity(real *pb.RealRefT) string {
	key := real.Key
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
		encoded = binary.BigEndian.AppendUint16(append(encoded, 1), uint16(pb.Value(key.Port)))
	}
	encoded = binary.BigEndian.AppendUint16(encoded, uint16(len(real.Incarnation)))
	return string(append(encoded, real.Incarnation...))
}

func (m *virtualView) eligible(position int, now uint64) bool {
	state := &m.States[position]
	return *state.AdminEnabled && state.ConfiguredWeight > 0 && m.deadlines[position] > now
}

func (m *virtualView) SelectorWeights(config *objectshm.VirtualServiceConfig, result *adaptiveState, now uint64) ([]string, []uint32) {
	adaptive := m.scheduler == pb.SchedulerWlc
	var identities []string
	if adaptive {
		identities = make([]string, len(m.States))
	}
	weights := make([]uint32, len(m.States))
	for idx, position := range m.order {
		state := &m.States[position]
		if adaptive {
			identities[idx] = selectorIdentity(state.Real)
		}
		if *state.AdminEnabled {
			config.RealServers[idx].EligibleUntilMs = m.deadlines[position]
		}
		if !m.eligible(position, now) {
			continue
		}
		weights[idx] = state.ConfiguredWeight
		if adaptive {
			weights[idx] = result.SelectorWeight(state.Real, weights[idx])
		}
	}
	return identities, weights
}

func configureSelector(previous *wlc.Selector, service *pb.VirtualServiceT, identities []string, weights, storage []uint32) ([]uint32, *wlc.Selector, error) {
	if pb.Value(service.Scheduler) == pb.SchedulerWlc {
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
	if pb.Value(service.Scheduler) != pb.SchedulerWrr {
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
