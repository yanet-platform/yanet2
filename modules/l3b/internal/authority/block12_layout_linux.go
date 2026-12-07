package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_writer.h"

static unsigned long block12_grant_bytes(void) {
	return sizeof(struct l3b_permit_grant_v1);
}

static unsigned long block12_slot_bytes(void) {
	return L3B_MUTATION_SLOT_BYTES;
}

static unsigned long block12_prefix_bytes(void) {
	return sizeof(struct l3b_role_arena) + sizeof(struct l3b_writer_domain_v1) +
	       sizeof(struct l3b_permit_registry_v1);
}

static unsigned long block12_health_header_bytes(void) {
	return sizeof(struct l3b_health_control_v1);
}

static unsigned long block12_target_head_bytes(void) {
	return sizeof(struct l3b_target_head_v1);
}

static unsigned long block12_health_record_bytes(void) {
	return sizeof(struct l3b_health_record_v1);
}

static unsigned long block12_alignment(void) {
	return L3B_ROLE_ARENA_ALIGNMENT;
}

static int block12_layout_field(
	const struct l3b_block12_capacity *capacity, int field,
	unsigned long long *value
) {
	// 0 mutation offset, 1 target heads, 2 health, 3 total.
	struct l3b_writer_layout layout;
	if (!l3b_writer_layout(capacity, &layout)) {
		return 0;
	}
	switch (field) {
	case 0:
		*value = layout.mutation_offset;
		break;
	case 1:
		*value = layout.target_heads_offset;
		break;
	case 2:
		*value = layout.health_offset;
		break;
	case 3:
		*value = layout.total_bytes;
		break;
	default:
		return 0;
	}

	return 1;
}
*/
import "C"

// Block12Capacity is the restart-scoped provisioning of block 12. The zero
// value is not a layout: permits and journal slots are required.
type Block12Capacity struct {
	Permits           uint64
	MutationSlots     uint64
	TargetHeads       uint64
	HealthAssignments uint64
	HealthStreams     uint64
	HealthCheckers    uint64
	HealthOutcomes    uint64
	HealthObligations uint64
}

// Block12Bytes returns the exact block-12 size, or false when the capacities
// are refused. This is the only sizing path the backend uses.
func Block12Bytes(capacity Block12Capacity) (uint64, bool) {
	native := C.struct_l3b_block12_capacity{
		permit_capacity:    C.uint64_t(capacity.Permits),
		mutation_slots:     C.uint64_t(capacity.MutationSlots),
		target_heads:       C.uint64_t(capacity.TargetHeads),
		health_assignments: C.uint64_t(capacity.HealthAssignments),
		health_streams:     C.uint64_t(capacity.HealthStreams),
		health_checkers:    C.uint64_t(capacity.HealthCheckers),
		health_outcomes:    C.uint64_t(capacity.HealthOutcomes),
		health_obligations: C.uint64_t(capacity.HealthObligations),
	}
	bytes := uint64(C.l3b_writer_arena_bytes(&native))
	if bytes == 0 {
		return 0, false
	}

	return bytes, true
}

// Block12Geometry is the block-12 geometry a provisioned instance reports. The
// protected comparison reads it from the resolved domain, never from config.
type Block12Geometry struct {
	Capacity          Block12Capacity
	MutationOffset    uint64
	TargetHeadsOffset uint64
	HealthOffset      uint64
	TotalBytes        uint64
}

// Block12LayoutOf returns the canonical geometry of a capacity, or false when
// the capacities are refused. It is the same single layout Block12Bytes uses.
func Block12LayoutOf(capacity Block12Capacity) (Block12Geometry, bool) {
	native := C.struct_l3b_block12_capacity{
		permit_capacity:    C.uint64_t(capacity.Permits),
		mutation_slots:     C.uint64_t(capacity.MutationSlots),
		target_heads:       C.uint64_t(capacity.TargetHeads),
		health_assignments: C.uint64_t(capacity.HealthAssignments),
		health_streams:     C.uint64_t(capacity.HealthStreams),
		health_checkers:    C.uint64_t(capacity.HealthCheckers),
		health_outcomes:    C.uint64_t(capacity.HealthOutcomes),
		health_obligations: C.uint64_t(capacity.HealthObligations),
	}
	var fields [4]C.ulonglong
	for field := range fields {
		if C.block12_layout_field(&native, C.int(field), &fields[field]) == 0 {
			return Block12Geometry{}, false
		}
	}

	return Block12Geometry{
		Capacity:          capacity,
		MutationOffset:    uint64(fields[0]),
		TargetHeadsOffset: uint64(fields[1]),
		HealthOffset:      uint64(fields[2]),
		TotalBytes:        uint64(fields[3]),
	}, true
}

// Block12Sizes reports the sealed record sizes the layout is built from.
func Block12Sizes() (grant, slot, prefix, heads, healthHeader, healthRecord, alignment uint64) {
	return uint64(C.block12_grant_bytes()),
		uint64(C.block12_slot_bytes()),
		uint64(C.block12_prefix_bytes()),
		uint64(C.block12_target_head_bytes()),
		uint64(C.block12_health_header_bytes()),
		uint64(C.block12_health_record_bytes()),
		uint64(C.block12_alignment())
}
