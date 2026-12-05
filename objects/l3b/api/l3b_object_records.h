#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "l3b_accepted_snapshot.h"
#include "l3b_arena.h"
#include "l3b_journal.h"

/* Immutable object records of the v2 authority.
 *
 * The object-role ABI is fixed by Design 3.2 and 3.4: the claim cell equals the
 * block number, the block owns one role arena and the record is not allocated
 * through the legacy block-base helpers. Only the two records this mutation
 * path needs are described here; the Service and ModuleConfig records keep
 * their own layouts and are not reinterpreted by these structures.
 *
 * Every record is immutable after sealing: the body, the tails, the checksum
 * and the zero padding are written first, and the sealed state is the last
 * release store. A reader never sees a sealed record whose body is incomplete.
 */

#define L3B_VS_BLOCK 3u
#define L3B_VS_CLAIM 3u
#define L3B_VS_ROLE 3u
#define L3B_VS_ARENA_FORMAT UINT64_C(0x56534152454e0001)
#define L3B_VS_RECORD_FORMAT UINT32_C(0x56535201)

#define L3B_VS_PAYLOAD_BLOCK 4u
#define L3B_VS_PAYLOAD_CLAIM 4u
#define L3B_VS_PAYLOAD_ROLE 4u
#define L3B_VS_PAYLOAD_ARENA_FORMAT UINT64_C(0x5653504152000001)
#define L3B_VS_PAYLOAD_RECORD_FORMAT UINT32_C(0x56535001)

/* state=0 is a record still being built; state=1 is sealed. */
#define L3B_OBJECT_BUILDING UINT64_C(0)
#define L3B_OBJECT_SEALED UINT64_C(1)

/* The virtual service record: the stable object with its exact incarnation.
 *
 * A replacement keeps `incarnation` and takes a new
 * `record.allocation.identity` and a new operation; every other field,
 * including every runtime reference, is copied. Only `enabled` of one real
 * moves, and it moves in the payload record. This record has no tails: its
 * bytes are exactly this size. */
struct l3b_vs_record_v1 {
	struct l3b_arena_record record;
	struct l3b_allocation_ref predecessor;
	uint64_t checksum;
	uint64_t incarnation;
	struct l3b_accepted_name name;
	struct l3b_allocation_ref service;
	uint64_t service_incarnation;
	struct l3b_allocation_ref payload;
	struct l3b_allocation_ref session_front;
	struct l3b_allocation_ref session_back;
	struct l3b_allocation_ref health;
	struct l3b_allocation_ref wlc;
	struct l3b_allocation_ref counters;
	struct l3b_allocation_ref cleanup;
	uint64_t chain_generation;
	uint32_t accepted_slots;
	uint32_t reserved;
};

_Static_assert(sizeof(struct l3b_vs_record_v1) == 296, "vs record size");
_Static_assert(
	offsetof(struct l3b_vs_record_v1, predecessor) == 32,
	"vs predecessor offset"
);
_Static_assert(
	offsetof(struct l3b_vs_record_v1, checksum) == 48, "vs checksum offset"
);
_Static_assert(
	offsetof(struct l3b_vs_record_v1, incarnation) == 56,
	"vs incarnation offset"
);
_Static_assert(offsetof(struct l3b_vs_record_v1, name) == 64, "vs name offset");
_Static_assert(
	offsetof(struct l3b_vs_record_v1, service) == 144, "vs service offset"
);
_Static_assert(
	offsetof(struct l3b_vs_record_v1, payload) == 168, "vs payload offset"
);
_Static_assert(
	offsetof(struct l3b_vs_record_v1, chain_generation) == 280,
	"vs chain generation offset"
);
_Static_assert(
	offsetof(struct l3b_vs_record_v1, accepted_slots) == 288,
	"vs accepted slots offset"
);

/* The virtual service payload: the frozen export body and the native real
 * state.
 *
 * The export is the version-1 body of EncodeVirtualServiceExport, byte for
 * byte; this record adds no second codec and no metadata. The real-state rows
 * follow the export in authored order, and `real_state_offset` is either zero
 * for an empty tail or the 8-byte aligned record-relative offset of the first
 * row. */
struct l3b_vs_payload_v1 {
	struct l3b_arena_record record;
	struct l3b_allocation_ref predecessor;
	uint64_t checksum;
	uint64_t owner_incarnation;
	uint32_t export_offset;
	uint32_t export_bytes;
	uint32_t real_state_offset;
	uint32_t real_state_count;
	uint64_t reserved;
};

_Static_assert(sizeof(struct l3b_vs_payload_v1) == 88, "vs payload size");
_Static_assert(
	offsetof(struct l3b_vs_payload_v1, owner_incarnation) == 56,
	"vs payload owner offset"
);
_Static_assert(
	offsetof(struct l3b_vs_payload_v1, real_state_offset) == 72,
	"vs payload rows offset"
);
_Static_assert(
	offsetof(struct l3b_vs_payload_v1, real_state_count) == 76,
	"vs payload rows count offset"
);

/* One real-state row: the exact real incarnation, its configured weight and the
 * explicit administrative state. A new or re-added real is explicitly disabled.
 */
struct l3b_vs_real_state_row {
	uint64_t incarnation;
	uint32_t configured_weight;
	uint8_t admin_enabled;
	uint8_t reserved[3];
};

_Static_assert(
	sizeof(struct l3b_vs_real_state_row) == 16, "real state row size"
);
_Static_assert(
	offsetof(struct l3b_vs_real_state_row, admin_enabled) == 12,
	"real state admin offset"
);

/* FNV-1a over exactly `length` bytes with the checksum word treated as zero.
 *
 * This is the checksum Design 3.4 names for every object record; the sealed
 * state word is not cleared, because the checksum is taken before the body is
 * sealed and is verified against the same bytes afterwards. */
static inline uint64_t
l3b_object_checksum(
	const uint8_t *bytes, size_t length, size_t checksum_offset
) {
	uint64_t checksum = UINT64_C(14695981039346656037);
	for (size_t index = 0; index < length; ++index) {
		const uint8_t byte =
			index >= checksum_offset &&
					index < checksum_offset +
							sizeof(uint64_t)
				? 0
				: bytes[index];
		checksum = (checksum ^ byte) * UINT64_C(1099511628211);
	}

	return checksum;
}

/* The same checksum over the image a sealed record will have.
 *
 * The writer must hash the sealed bytes before the cell holds them, so the
 * state word is substituted in the calculation only, from the native bytes of
 * the SEALED constant. Nothing is written to the cell here: the release store
 * in the writer is the first assignment of the sealed state. */
static inline uint64_t
l3b_object_checksum_sealed(
	const uint8_t *bytes,
	size_t length,
	size_t checksum_offset,
	size_t state_offset
) {
	const uint64_t sealed = L3B_OBJECT_SEALED;
	const uint8_t *state = (const uint8_t *)&sealed;
	uint64_t checksum = UINT64_C(14695981039346656037);
	for (size_t index = 0; index < length; ++index) {
		uint8_t byte = bytes[index];
		if (index >= checksum_offset &&
		    index < checksum_offset + sizeof(uint64_t)) {
			byte = 0;
		} else if (index >= state_offset &&
			   index < state_offset + sizeof(uint64_t)) {
			byte = state[index - state_offset];
		}
		checksum = (checksum ^ byte) * UINT64_C(1099511628211);
	}

	return checksum;
}

/* Check the canonical tail geometry of one payload record.
 *
 * Every tail offset is record-relative, zero if and only if the tail is empty
 * and otherwise 8-byte aligned; the export precedes the rows; the rows end
 * exactly at `record.bytes` after the final zero padding, and the padding is
 * zero. */
static inline bool
l3b_vs_payload_tails_valid(
	const struct l3b_vs_payload_v1 *payload, size_t bytes
) {
	if (payload == NULL || bytes < sizeof(*payload) ||
	    bytes != payload->record.bytes) {
		return false;
	}
	const uint8_t *base = (const uint8_t *)payload;
	const size_t export_offset = payload->export_offset;
	const size_t export_bytes = payload->export_bytes;
	const size_t row_offset = payload->real_state_offset;
	const size_t row_count = payload->real_state_count;
	if ((export_bytes == 0) != (export_offset == 0) ||
	    (row_count == 0) != (row_offset == 0)) {
		return false;
	}
	if (export_bytes != 0) {
		if (export_offset != sizeof(*payload) ||
		    export_offset % 8 != 0 ||
		    export_bytes > bytes - export_offset) {
			return false;
		}
	}
	const size_t after_export = export_bytes == 0
					    ? sizeof(*payload)
					    : export_offset + export_bytes;
	if (row_count != 0) {
		const size_t aligned = (after_export + 7) / 8 * 8;
		if (row_offset != aligned || row_offset % 8 != 0 ||
		    row_count > (bytes - row_offset) /
					sizeof(struct l3b_vs_real_state_row) ||
		    row_offset + row_count * sizeof(struct l3b_vs_real_state_row
					     ) >
			    bytes) {
			return false;
		}
	}
	const size_t used =
		row_count == 0
			? after_export
			: row_offset +
				  row_count *
					  sizeof(struct l3b_vs_real_state_row);
	const size_t padded = (used + 7) / 8 * 8;
	if (padded != bytes) {
		return false;
	}
	for (size_t index = used; index < padded; ++index) {
		if (base[index] != 0) {
			return false;
		}
	}

	return true;
}

/* Verify one sealed virtual service record.
 *
 * The record must be the exact fixed size, carry the record format, a nonzero
 * operation, a nonzero allocation identity and the stable incarnation; the
 * predecessor rule is checked by the caller, which knows whether this is a
 * create or a replacement. The checksum is recomputed over the exact bytes. */
static inline bool
l3b_vs_record_valid(const struct l3b_vs_record_v1 *record) {
	if (record == NULL || record->record.format != L3B_VS_RECORD_FORMAT ||
	    record->record.bytes != sizeof(*record) ||
	    __atomic_load_n(&record->record.state, __ATOMIC_ACQUIRE) !=
		    L3B_OBJECT_SEALED ||
	    record->record.operation == 0 ||
	    record->record.allocation.identity == 0 ||
	    record->incarnation == 0 || record->reserved != 0 ||
	    !l3b_accepted_name_valid(&record->name) ||
	    record->checksum !=
		    l3b_object_checksum(
			    (const uint8_t *)record,
			    sizeof(*record),
			    offsetof(struct l3b_vs_record_v1, checksum)
		    )) {
		return false;
	}

	return true;
}

/* Write one virtual service record in place.
 *
 * The shared layout is owned by C: the caller passes semantic fields and C
 * writes the native words, the zero reserved fields and the checksum, and
 * publishes the sealed state last. Go never copies its own byte image into the
 * arena; it passes this request, so there is exactly one encoder for the shared
 * bytes.
 *
 * The checksum is computed over the final bytes with the checksum word cleared
 * while the record is still BUILDING; only then is the state release-stored. */
struct l3b_vs_record_fields {
	uint64_t allocation;
	uint64_t operation;
	struct l3b_allocation_ref predecessor;
	uint64_t incarnation;
	const char *name;
	uint64_t name_bytes;
	struct l3b_allocation_ref service;
	uint64_t service_incarnation;
	struct l3b_allocation_ref payload;
	struct l3b_allocation_ref session_front;
	struct l3b_allocation_ref session_back;
	struct l3b_allocation_ref health;
	struct l3b_allocation_ref wlc;
	struct l3b_allocation_ref counters;
	struct l3b_allocation_ref cleanup;
	uint64_t chain_generation;
	uint32_t accepted_slots;
};

static inline bool
l3b_vs_record_write(
	struct l3b_vs_record_v1 *record,
	const struct l3b_vs_record_fields *fields
) {
	if (record == NULL || fields == NULL || fields->allocation == 0 ||
	    fields->operation == 0 || fields->incarnation == 0 ||
	    fields->name == NULL || fields->name_bytes == 0 ||
	    fields->name_bytes > sizeof(record->name.bytes) ||
	    fields->service.location == 0 || fields->service.identity == 0 ||
	    fields->payload.location == 0 || fields->payload.identity == 0 ||
	    (fields->predecessor.location == 0) !=
		    (fields->predecessor.identity == 0) ||
	    __atomic_load_n(&record->record.state, __ATOMIC_SEQ_CST) !=
		    L3B_OBJECT_BUILDING) {
		return false;
	}
	memset(record, 0, sizeof(*record));
	record->record.allocation.identity = fields->allocation;
	record->record.format = L3B_VS_RECORD_FORMAT;
	record->record.bytes = sizeof(*record);
	record->record.operation = fields->operation;
	record->predecessor = fields->predecessor;
	record->incarnation = fields->incarnation;
	record->name.length = (uint8_t)fields->name_bytes;
	memcpy(record->name.bytes, fields->name, fields->name_bytes);
	if (!l3b_accepted_name_valid(&record->name)) {
		return false;
	}
	record->service = fields->service;
	record->service_incarnation = fields->service_incarnation;
	record->payload = fields->payload;
	record->session_front = fields->session_front;
	record->session_back = fields->session_back;
	record->health = fields->health;
	record->wlc = fields->wlc;
	record->counters = fields->counters;
	record->cleanup = fields->cleanup;
	record->chain_generation = fields->chain_generation;
	record->accepted_slots = fields->accepted_slots;
	record->reserved = 0;
	// The checksum covers the sealed image: the state word is part of the
	// hashed bytes, so the native SEALED value is substituted in the
	// calculation only. The release store below is the first write of that
	// value into the cell, and a reader that recomputes the checksum over a
	// sealed record gets the same number.
	record->checksum = 0;
	record->checksum = l3b_object_checksum_sealed(
		(const uint8_t *)record,
		sizeof(*record),
		offsetof(struct l3b_vs_record_v1, checksum),
		offsetof(struct l3b_vs_record_v1, record.state)
	);
	__atomic_store_n(
		&record->record.state, L3B_OBJECT_SEALED, __ATOMIC_RELEASE
	);

	return true;
}

/* The payload the caller asks C to write. */
struct l3b_vs_payload_fields {
	uint64_t allocation;
	uint64_t operation;
	struct l3b_allocation_ref predecessor;
	uint64_t owner_incarnation;
	const uint8_t *export_bytes;
	uint64_t export_length;
	const struct l3b_vs_real_state_row *rows;
	uint64_t row_count;
};

/* Check the canonical tail geometry before anything is written. */
static inline bool
l3b_vs_payload_geometry(
	uint64_t export_length,
	uint64_t row_count,
	uint64_t *export_offset,
	uint64_t *row_offset,
	uint64_t *record_bytes
) {
	if (export_offset == NULL || row_offset == NULL ||
	    record_bytes == NULL) {
		return false;
	}
	const uint64_t fixed = sizeof(struct l3b_vs_payload_v1);
	// The bounds are checked before any addition or multiplication, not
	// after: a declared length or count cannot make the arithmetic wrap and
	// then be rejected by a post-check.
	if (export_length > UINT32_MAX || export_length > UINT32_MAX - fixed) {
		return false;
	}
	if (row_count >
	    (UINT32_MAX - fixed) / sizeof(struct l3b_vs_real_state_row)) {
		return false;
	}
	const uint64_t export_end = fixed + export_length;
	const uint64_t aligned = (export_end + 7) / 8 * 8;
	const uint64_t rows_end =
		row_count == 0
			? aligned
			: aligned +
				  row_count *
					  sizeof(struct l3b_vs_real_state_row);
	const uint64_t total = (rows_end + 7) / 8 * 8;
	if (aligned > UINT32_MAX || total > UINT32_MAX) {
		return false;
	}
	*export_offset = export_length == 0 ? 0 : fixed;
	*row_offset = row_count == 0 ? 0 : aligned;
	*record_bytes = total;

	return true;
}

/* Write the payload body, its tails and the checksum, then publish the state.
 */
static inline bool
l3b_vs_payload_write(
	struct l3b_vs_payload_v1 *record,
	uint64_t record_bytes,
	const struct l3b_vs_payload_fields *fields
) {
	if (record == NULL || fields == NULL || fields->allocation == 0 ||
	    fields->operation == 0 || fields->owner_incarnation == 0 ||
	    (fields->export_length != 0 && fields->export_bytes == NULL) ||
	    (fields->row_count != 0 && fields->rows == NULL) ||
	    record_bytes < sizeof(*record) ||
	    __atomic_load_n(&record->record.state, __ATOMIC_SEQ_CST) !=
		    L3B_OBJECT_BUILDING) {
		return false;
	}
	// A real's incarnation is one nonzero identity: a zero row is not a
	// real, and the writer refuses it before it writes anything.
	for (uint64_t index = 0; index < fields->row_count; ++index) {
		if (fields->rows[index].incarnation == 0) {
			return false;
		}
	}
	uint64_t export_offset = 0;
	uint64_t row_offset = 0;
	uint64_t expected = 0;
	if (!l3b_vs_payload_geometry(
		    fields->export_length,
		    fields->row_count,
		    &export_offset,
		    &row_offset,
		    &expected
	    ) ||
	    expected != record_bytes) {
		return false;
	}
	uint8_t *bytes = (uint8_t *)record;
	memset(bytes, 0, record_bytes);
	record->record.allocation.identity = fields->allocation;
	record->record.format = L3B_VS_PAYLOAD_RECORD_FORMAT;
	record->record.bytes = (uint32_t)record_bytes;
	record->record.operation = fields->operation;
	record->predecessor = fields->predecessor;
	record->owner_incarnation = fields->owner_incarnation;
	record->export_offset = (uint32_t)export_offset;
	record->export_bytes = (uint32_t)fields->export_length;
	record->real_state_offset = (uint32_t)row_offset;
	record->real_state_count = (uint32_t)fields->row_count;
	if (fields->export_length != 0) {
		memcpy(bytes + export_offset,
		       fields->export_bytes,
		       fields->export_length);
	}
	for (uint64_t index = 0; index < fields->row_count; ++index) {
		memcpy(bytes + row_offset +
			       index * sizeof(struct l3b_vs_real_state_row),
		       &fields->rows[index],
		       sizeof(struct l3b_vs_real_state_row));
	}
	record->checksum = 0;
	record->checksum = l3b_object_checksum_sealed(
		bytes,
		record_bytes,
		offsetof(struct l3b_vs_payload_v1, checksum),
		offsetof(struct l3b_vs_payload_v1, record.state)
	);
	__atomic_store_n(
		&record->record.state, L3B_OBJECT_SEALED, __ATOMIC_RELEASE
	);

	return true;
}

#define L3B_SERVICE_BLOCK 2u
#define L3B_SERVICE_CLAIM 2u
#define L3B_SERVICE_ROLE 2u
#define L3B_SERVICE_ARENA_FORMAT UINT64_C(0x5356434152000001)
#define L3B_SERVICE_RECORD_FORMAT UINT32_C(0x53564301)

/* The service record: the stable parent every virtual service names.
 *
 * It is immutable after sealing. The policy references are whole pairs: both
 * are absent or both are present, because a service without a policy is a fact
 * and a service with half of one is not. The export is the version-1 body of
 * EncodeServiceExport, byte for byte, and it is never empty: a service that
 * cannot be read back is not an accepted service. */
struct l3b_service_record_v1 {
	struct l3b_arena_record record;
	struct l3b_allocation_ref predecessor;
	uint64_t checksum;
	uint64_t incarnation;
	struct l3b_accepted_name name;
	struct l3b_allocation_ref compiled_policy;
	struct l3b_allocation_ref policy_counters;
	uint32_t export_offset;
	uint32_t export_bytes;
};

_Static_assert(
	sizeof(struct l3b_service_record_v1) == 184, "service record size"
);
_Static_assert(
	offsetof(struct l3b_service_record_v1, predecessor) == 32,
	"service predecessor offset"
);
_Static_assert(
	offsetof(struct l3b_service_record_v1, checksum) == 48,
	"service checksum offset"
);
_Static_assert(
	offsetof(struct l3b_service_record_v1, incarnation) == 56,
	"service incarnation offset"
);
_Static_assert(
	offsetof(struct l3b_service_record_v1, name) == 64,
	"service name offset"
);
_Static_assert(
	offsetof(struct l3b_service_record_v1, compiled_policy) == 144,
	"service compiled policy offset"
);
_Static_assert(
	offsetof(struct l3b_service_record_v1, policy_counters) == 160,
	"service policy counters offset"
);
_Static_assert(
	offsetof(struct l3b_service_record_v1, export_offset) == 176,
	"service export offset"
);
_Static_assert(
	offsetof(struct l3b_service_record_v1, export_bytes) == 180,
	"service export bytes offset"
);

/* The exact length of one service record with this export. */
static inline bool
l3b_service_geometry(uint64_t export_length, uint64_t *record_bytes) {
	if (record_bytes == NULL || export_length == 0 ||
	    export_length > UINT32_MAX - sizeof(struct l3b_service_record_v1)) {
		return false;
	}
	const uint64_t fixed = sizeof(struct l3b_service_record_v1);
	const uint64_t end = fixed + export_length;
	const uint64_t aligned = (end + 7) / 8 * 8;
	if (aligned > UINT32_MAX) {
		return false;
	}
	*record_bytes = aligned;

	return true;
}

/* Check the canonical tail geometry of one service record. */
static inline bool
l3b_service_record_tails_valid(
	const struct l3b_service_record_v1 *service, size_t bytes
) {
	if (service == NULL || bytes != service->record.bytes ||
	    bytes < sizeof(*service) || service->export_bytes == 0 ||
	    service->export_offset != sizeof(*service)) {
		return false;
	}
	const size_t export_end =
		(size_t)service->export_offset + service->export_bytes;
	if (export_end > bytes) {
		return false;
	}
	const size_t padded = (export_end + 7) / 8 * 8;
	if (padded != bytes) {
		return false;
	}
	const uint8_t *base = (const uint8_t *)service;
	for (size_t index = export_end; index < padded; ++index) {
		if (base[index] != 0) {
			return false;
		}
	}

	return true;
}

/* Verify one sealed service record. */
static inline bool
l3b_service_record_valid(const struct l3b_service_record_v1 *service) {
	if (service == NULL ||
	    service->record.format != L3B_SERVICE_RECORD_FORMAT ||
	    !l3b_service_record_tails_valid(service, service->record.bytes) ||
	    __atomic_load_n(&service->record.state, __ATOMIC_SEQ_CST) !=
		    L3B_OBJECT_SEALED ||
	    service->record.allocation.identity == 0 ||
	    service->record.operation == 0 || service->incarnation == 0 ||
	    !l3b_accepted_name_valid(&service->name) ||
	    (service->compiled_policy.location == 0) !=
		    (service->compiled_policy.identity == 0) ||
	    (service->policy_counters.location == 0) !=
		    (service->policy_counters.identity == 0) ||
	    (service->compiled_policy.location == 0) !=
		    (service->policy_counters.location == 0)) {
		return false;
	}
	const uint8_t *bytes = (const void *)service;
	uint64_t checksum = l3b_object_checksum_sealed(
		bytes,
		service->record.bytes,
		offsetof(struct l3b_service_record_v1, checksum),
		offsetof(struct l3b_service_record_v1, record.state)
	);

	return service->checksum == checksum;
}

struct l3b_service_record_fields {
	uint64_t allocation;
	uint64_t operation;
	struct l3b_allocation_ref predecessor;
	uint64_t incarnation;
	const char *name;
	uint64_t name_bytes;
	struct l3b_allocation_ref compiled_policy;
	struct l3b_allocation_ref policy_counters;
	const uint8_t *export_data;
	uint64_t export_length;
};

/* Write the service body, its export and the checksum, then publish the state.
 */
static inline bool
l3b_service_record_write(
	struct l3b_service_record_v1 *record,
	uint64_t record_bytes,
	const struct l3b_service_record_fields *fields
) {
	if (record == NULL || fields == NULL || fields->allocation == 0 ||
	    fields->operation == 0 || fields->incarnation == 0 ||
	    fields->name == NULL || fields->name_bytes == 0 ||
	    fields->export_data == NULL || fields->export_length == 0 ||
	    __atomic_load_n(&record->record.state, __ATOMIC_SEQ_CST) !=
		    L3B_OBJECT_BUILDING) {
		return false;
	}
	uint64_t expected = 0;
	if (!l3b_service_geometry(fields->export_length, &expected) ||
	    expected != record_bytes) {
		return false;
	}
	if (fields->name_bytes > sizeof(record->name.bytes)) {
		return false;
	}
	uint8_t *bytes = (uint8_t *)record;
	memset(bytes, 0, record_bytes);
	record->name.length = (uint8_t)fields->name_bytes;
	memcpy(record->name.bytes, fields->name, fields->name_bytes);
	if (!l3b_accepted_name_valid(&record->name)) {
		return false;
	}
	record->record.allocation.identity = fields->allocation;
	record->record.format = L3B_SERVICE_RECORD_FORMAT;
	record->record.bytes = (uint32_t)record_bytes;
	record->record.operation = fields->operation;
	record->predecessor = fields->predecessor;
	record->incarnation = fields->incarnation;
	record->compiled_policy = fields->compiled_policy;
	record->policy_counters = fields->policy_counters;
	record->export_offset = (uint32_t)sizeof(*record);
	record->export_bytes = (uint32_t)fields->export_length;
	memcpy(bytes + record->export_offset,
	       fields->export_data,
	       fields->export_length);
	record->checksum = 0;
	record->checksum = l3b_object_checksum_sealed(
		bytes,
		record_bytes,
		offsetof(struct l3b_service_record_v1, checksum),
		offsetof(struct l3b_service_record_v1, record.state)
	);
	__atomic_store_n(
		&record->record.state, L3B_OBJECT_SEALED, __ATOMIC_RELEASE
	);

	return true;
}
