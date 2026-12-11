#pragma once

#include "l3b_arena.h"

#define L3B_ACCEPTED_SNAPSHOT_ARENA_FORMAT UINT64_C(0x534e415041520001)
#define L3B_ACCEPTED_SNAPSHOT_ARENA_ROLE UINT32_C(1)
#define L3B_ACCEPTED_SNAPSHOT_FORMAT_V1 UINT32_C(0x534e5001)
#define L3B_ACCEPTED_SNAPSHOT_SEALED UINT64_C(1)

#define L3B_ACCEPTED_SNAPSHOT_BLOCK_A 0u
#define L3B_ACCEPTED_SNAPSHOT_BLOCK_B 13u

/*
 * Private layout for names admitted by the current v2 validator.
 *
 * shortcut: 79 bytes until #3763 extends storage and validation to 255 bytes
 * before the v2 service is enabled.
 */
struct l3b_accepted_name {
	uint8_t length;
	uint8_t bytes[79];
};

struct l3b_accepted_snapshot_row {
	struct l3b_accepted_name name;
	struct l3b_allocation_ref record;
	uint64_t member_revision;
};

struct l3b_accepted_snapshot_v1 {
	struct l3b_arena_record record;
	struct l3b_allocation_ref predecessor;
	uint64_t checksum;
	uint64_t service_revision;
	uint64_t virtual_service_revision;
	uint64_t module_config_revision;
	uint32_t service_count;
	uint32_t virtual_service_count;
	uint32_t module_config_count;
	uint32_t reserved;
	struct l3b_accepted_snapshot_row rows[];
};

_Static_assert(
	sizeof(struct l3b_accepted_name) == 80, "l3b accepted name size"
);
_Static_assert(
	sizeof(struct l3b_accepted_snapshot_row) == 104,
	"l3b accepted snapshot row size"
);
_Static_assert(
	offsetof(struct l3b_accepted_snapshot_v1, record) == 0,
	"l3b accepted snapshot record prefix"
);
_Static_assert(
	offsetof(struct l3b_accepted_snapshot_v1, rows) == 96,
	"l3b accepted snapshot header size"
);
_Static_assert(
	sizeof(struct l3b_accepted_snapshot_v1) == 96,
	"l3b accepted snapshot size"
);

static inline bool
l3b_accepted_name_valid(const struct l3b_accepted_name *name) {
	if (name == NULL || name->length == 0 ||
	    name->length > sizeof(name->bytes)) {
		return false;
	}
	for (size_t index = 0; index < sizeof(name->bytes); ++index) {
		const uint8_t byte = name->bytes[index];
		if (index >= name->length) {
			if (byte != 0) {
				return false;
			}
			continue;
		}
		if ((byte < 'A' || byte > 'Z') && (byte < 'a' || byte > 'z') &&
		    (byte < '0' || byte > '9') && byte != '_' && byte != '-' &&
		    byte != '.') {
			return false;
		}
	}
	return true;
}

static inline int
l3b_accepted_name_compare(
	const struct l3b_accepted_name *left,
	const struct l3b_accepted_name *right
) {
	const size_t common =
		left->length < right->length ? left->length : right->length;
	const int compared = memcmp(left->bytes, right->bytes, common);
	if (compared != 0) {
		return compared;
	}
	return (left->length > right->length) - (left->length < right->length);
}

/* The checksum covers the complete sealed record with its own word cleared. */
static inline uint64_t
l3b_accepted_snapshot_checksum(const struct l3b_accepted_snapshot_v1 *snapshot
) {
	const uint8_t *bytes = (const void *)snapshot;
	const size_t checksum_offset =
		offsetof(struct l3b_accepted_snapshot_v1, checksum);
	uint64_t checksum = UINT64_C(14695981039346656037);
	for (size_t index = 0; index < snapshot->record.bytes; ++index) {
		const uint8_t byte =
			index >= checksum_offset &&
					index < checksum_offset +
							sizeof(snapshot->checksum
							)
				? 0
				: bytes[index];
		checksum = (checksum ^ byte) * UINT64_C(1099511628211);
	}
	return checksum;
}

static inline bool
l3b_accepted_snapshot_rows_valid(
	const struct l3b_accepted_snapshot_v1 *snapshot,
	size_t first,
	size_t count,
	bool service
) {
	for (size_t index = 0; index < count; ++index) {
		const struct l3b_accepted_snapshot_row *row =
			&snapshot->rows[first + index];
		if (!l3b_accepted_name_valid(&row->name) ||
		    row->record.location == 0 || row->record.identity == 0 ||
		    (service ? row->member_revision == 0
			     : row->member_revision != 0) ||
		    (index != 0 &&
		     l3b_accepted_name_compare(
			     &snapshot->rows[first + index - 1].name, &row->name
		     ) >= 0)) {
			return false;
		}
	}
	return true;
}

/* The caller bounds and retains the complete record before validation. */
static inline bool
l3b_accepted_snapshot_valid(
	const struct l3b_accepted_snapshot_v1 *snapshot,
	struct l3b_allocation_ref ref,
	uint64_t operation
) {
	if (snapshot == NULL || ref.location == 0 || ref.identity == 0) {
		return false;
	}
	// Acquire the seal before reading any field the publisher initialized.
	const uint64_t state =
		__atomic_load_n(&snapshot->record.state, __ATOMIC_ACQUIRE);
	if (state != L3B_ACCEPTED_SNAPSHOT_SEALED ||
	    snapshot->record.allocation.identity != ref.identity ||
	    snapshot->record.format != L3B_ACCEPTED_SNAPSHOT_FORMAT_V1 ||
	    snapshot->record.bytes < sizeof(*snapshot) ||
	    snapshot->record.operation != operation ||
	    snapshot->service_revision == 0 ||
	    snapshot->virtual_service_revision == 0 ||
	    snapshot->module_config_revision == 0 || snapshot->reserved != 0) {
		return false;
	}
	const size_t service_count = snapshot->service_count;
	const size_t virtual_service_count = snapshot->virtual_service_count;
	const size_t module_config_count = snapshot->module_config_count;
	if (service_count > SIZE_MAX - virtual_service_count ||
	    service_count + virtual_service_count >
		    SIZE_MAX - module_config_count) {
		return false;
	}
	const size_t row_count =
		service_count + virtual_service_count + module_config_count;
	if (row_count > (SIZE_MAX - sizeof(*snapshot)) /
				sizeof(struct l3b_accepted_snapshot_row) ||
	    (operation == 0 &&
	     (row_count != 0 || snapshot->predecessor.location != 0 ||
	      snapshot->predecessor.identity != 0)) ||
	    (operation != 0 &&
	     (snapshot->predecessor.location == 0 ||
	      snapshot->predecessor.identity == 0 ||
	      snapshot->predecessor.location == ref.location ||
	      snapshot->predecessor.identity == ref.identity)) ||
	    snapshot->record.bytes !=
		    sizeof(*snapshot
		    ) + row_count * sizeof(struct l3b_accepted_snapshot_row) ||
	    snapshot->checksum != l3b_accepted_snapshot_checksum(snapshot)) {
		return false;
	}
	return l3b_accepted_snapshot_rows_valid(
		       snapshot, 0, service_count, true
	       ) &&
	       l3b_accepted_snapshot_rows_valid(
		       snapshot, service_count, virtual_service_count, false
	       ) &&
	       l3b_accepted_snapshot_rows_valid(
		       snapshot,
		       service_count + virtual_service_count,
		       module_config_count,
		       false
	       );
}
