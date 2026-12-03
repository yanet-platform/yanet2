#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "l3b_arena.h"
#include "l3b_object_records.h"

/* The two records of one Service policy pair.
 *
 * A service is accepted with its compiled policy and with the catalogue that
 * names its counters, and both records are built by the create itself: a pair
 * of references from outside the operation is not a pair this authority proved.
 * The roles are existing ones: block 1 carries the immutable compiled policy of
 * the control-plane slot, block 10 the counter catalogue, and the claim cell
 * equals the block number.
 *
 * Only an explicit empty policy is described here: a program with no ACL target
 * whose canonical frame ends in the `deny_all` tail. The record is not "no
 * policy" and must never be used for non-empty rules. */

#define L3B_SERVICE_POLICY_BLOCK 1u
#define L3B_SERVICE_POLICY_CLAIM 1u
#define L3B_SERVICE_POLICY_ROLE 1u
#define L3B_SERVICE_POLICY_ARENA_FORMAT UINT64_C(0x4c33425041520001)
#define L3B_SERVICE_POLICY_RECORD_FORMAT UINT32_C(0x4c335001)

#define L3B_POLICY_COUNTERS_BLOCK 10u
#define L3B_POLICY_COUNTERS_CLAIM 10u
#define L3B_POLICY_COUNTERS_ROLE 10u
#define L3B_POLICY_COUNTERS_ARENA_FORMAT UINT64_C(0x4c33424341520001)
#define L3B_POLICY_COUNTERS_RECORD_FORMAT UINT32_C(0x4c334301)

/* The largest record of either role: the frozen frame bound plus the header. */
#define L3B_SERVICE_POLICY_MAX_BYTES 832u

/* One block extent of a policy-pair arena: the role arena header plus the
 * frozen maximum of one record of that role.
 *
 * The guest bootstrap size cannot hold either record, and this is the one place
 * the number is written: the control plane's profile and the dataplane's
 * profile both take it from here, so attach compares equal bytes instead of two
 * guesses. */
#define L3B_SERVICE_POLICY_BLOCK_BYTES                                         \
	(sizeof(struct l3b_role_arena) + L3B_SERVICE_POLICY_MAX_BYTES)
#define L3B_POLICY_COUNTERS_MAX_WORKERS 45u

struct l3b_service_policy_v1 {
	struct l3b_arena_record record;
	uint64_t checksum;
	uint64_t service_incarnation;
	uint32_t frame_bytes;
	uint32_t rule_count;
	uint8_t frame[];
};

_Static_assert(
	offsetof(struct l3b_service_policy_v1, checksum) == 32,
	"service policy checksum offset"
);
_Static_assert(
	offsetof(struct l3b_service_policy_v1, service_incarnation) == 40,
	"service policy incarnation offset"
);
_Static_assert(
	offsetof(struct l3b_service_policy_v1, frame_bytes) == 48,
	"service policy frame offset"
);
_Static_assert(
	offsetof(struct l3b_service_policy_v1, frame) == 56,
	"service policy frame start"
);

struct l3b_policy_counter_row {
	uint64_t worker;
	uint64_t journal;
};

_Static_assert(
	sizeof(struct l3b_policy_counter_row) == 16, "policy counter row size"
);

struct l3b_policy_counters_v1 {
	struct l3b_arena_record record;
	uint64_t checksum;
	uint64_t service_incarnation;
	struct l3b_allocation_ref policy;
	struct l3b_allocation_ref roster;
	uint64_t dp_incarnation;
	uint64_t epoch;
	uint32_t worker_count;
	uint32_t words_per_worker;
	struct l3b_policy_counter_row rows[];
};

_Static_assert(
	offsetof(struct l3b_policy_counters_v1, checksum) == 32,
	"policy counters checksum offset"
);
_Static_assert(
	offsetof(struct l3b_policy_counters_v1, service_incarnation) == 40,
	"policy counters incarnation offset"
);
_Static_assert(
	offsetof(struct l3b_policy_counters_v1, policy) == 48,
	"policy counters policy offset"
);
_Static_assert(
	offsetof(struct l3b_policy_counters_v1, roster) == 64,
	"policy counters roster offset"
);
_Static_assert(
	offsetof(struct l3b_policy_counters_v1, dp_incarnation) == 80,
	"policy counters dp incarnation offset"
);
_Static_assert(
	offsetof(struct l3b_policy_counters_v1, epoch) == 88,
	"policy counters epoch offset"
);
_Static_assert(
	offsetof(struct l3b_policy_counters_v1, worker_count) == 96,
	"policy counters worker count offset"
);
_Static_assert(
	offsetof(struct l3b_policy_counters_v1, words_per_worker) == 100,
	"policy counters words offset"
);
_Static_assert(
	offsetof(struct l3b_policy_counters_v1, rows) == 104,
	"policy counters rows offset"
);

/* The exact length of one policy record: the header, the frame and its padding.
 */
static inline bool
l3b_service_policy_geometry(uint64_t frame_bytes, uint64_t *record_bytes) {
	if (record_bytes == NULL || frame_bytes == 0 ||
	    frame_bytes > L3B_SERVICE_POLICY_MAX_BYTES -
				  sizeof(struct l3b_service_policy_v1)) {
		return false;
	}
	const uint64_t end = sizeof(struct l3b_service_policy_v1) + frame_bytes;
	const uint64_t aligned = (end + 7) / 8 * 8;
	if (aligned > L3B_SERVICE_POLICY_MAX_BYTES) {
		return false;
	}
	*record_bytes = aligned;

	return true;
}

/* The exact length of one catalogue: the header and one row per worker. */
static inline bool
l3b_policy_counters_geometry(uint64_t workers, uint64_t *record_bytes) {
	if (record_bytes == NULL || workers == 0 ||
	    workers > L3B_POLICY_COUNTERS_MAX_WORKERS) {
		return false;
	}
	*record_bytes = sizeof(struct l3b_policy_counters_v1) +
			workers * sizeof(struct l3b_policy_counter_row);

	return true;
}

/* The largest catalogue the bound allows has to fit the block it lives in, and
 * one worker more has to be refused rather than truncated: 45 rows are 824
 * bytes of record and 864 with the arena header, while 46 would need 880. */
_Static_assert(
	sizeof(struct l3b_role_arena) +
			offsetof(struct l3b_policy_counters_v1, rows) +
			L3B_POLICY_COUNTERS_MAX_WORKERS *
				sizeof(struct l3b_policy_counter_row) <=
		L3B_SERVICE_POLICY_BLOCK_BYTES,
	"policy counters maximum fits its block"
);
_Static_assert(
	sizeof(struct l3b_role_arena) + L3B_SERVICE_POLICY_MAX_BYTES ==
		L3B_SERVICE_POLICY_BLOCK_BYTES,
	"policy block extent is the header and one maximum record"
);

/* The FNV-1a this tree uses for every object record, with the checksum word and
 * the published state word treated as zero. */
static inline uint64_t
l3b_service_policy_checksum(
	const uint8_t *bytes,
	size_t length,
	size_t checksum_offset,
	size_t state_offset
) {
	return l3b_object_checksum_sealed(
		bytes, length, checksum_offset, state_offset
	);
}

static inline bool
l3b_service_policy_valid(
	const struct l3b_service_policy_v1 *policy,
	struct l3b_allocation_ref reference,
	uint64_t operation
) {
	if (policy == NULL || operation == 0 || reference.location == 0 ||
	    reference.identity == 0 ||
	    policy->record.format != L3B_SERVICE_POLICY_RECORD_FORMAT ||
	    policy->record.operation != operation ||
	    policy->record.allocation.identity != reference.identity ||
	    __atomic_load_n(&policy->record.state, __ATOMIC_SEQ_CST) !=
		    L3B_OBJECT_SEALED ||
	    policy->service_incarnation == 0 || policy->frame_bytes == 0 ||
	    policy->rule_count != 0 || policy->record.bytes < sizeof(*policy) ||
	    policy->record.bytes !=
		    (uint32_t)((sizeof(*policy) + policy->frame_bytes + 7) / 8 *
			       8)) {
		return false;
	}
	const uint8_t *bytes = (const void *)policy;
	const uint64_t checksum = l3b_service_policy_checksum(
		bytes,
		policy->record.bytes,
		offsetof(struct l3b_service_policy_v1, checksum),
		offsetof(struct l3b_service_policy_v1, record.state)
	);

	return policy->checksum == checksum;
}

static inline bool
l3b_policy_counters_valid(
	const struct l3b_policy_counters_v1 *counters,
	struct l3b_allocation_ref reference,
	uint64_t operation
) {
	if (counters == NULL || operation == 0 || reference.location == 0 ||
	    reference.identity == 0 ||
	    counters->record.format != L3B_POLICY_COUNTERS_RECORD_FORMAT ||
	    counters->record.operation != operation ||
	    counters->record.allocation.identity != reference.identity ||
	    __atomic_load_n(&counters->record.state, __ATOMIC_SEQ_CST) !=
		    L3B_OBJECT_SEALED ||
	    counters->service_incarnation == 0 ||
	    counters->policy.location == 0 || counters->policy.identity == 0 ||
	    counters->roster.location == 0 || counters->roster.identity == 0 ||
	    counters->dp_incarnation == 0 || counters->epoch == 0 ||
	    counters->worker_count == 0 || counters->words_per_worker != 1) {
		return false;
	}
	uint64_t expected = 0;
	if (!l3b_policy_counters_geometry(counters->worker_count, &expected) ||
	    expected != counters->record.bytes) {
		return false;
	}
	const uint8_t *bytes = (const void *)counters;
	const uint64_t checksum = l3b_service_policy_checksum(
		bytes,
		counters->record.bytes,
		offsetof(struct l3b_policy_counters_v1, checksum),
		offsetof(struct l3b_policy_counters_v1, record.state)
	);

	return counters->checksum == checksum;
}

struct l3b_service_policy_fields {
	uint64_t allocation;
	uint64_t operation;
	uint64_t service_incarnation;
	const uint8_t *frame;
	uint64_t frame_bytes;
};

/* Write one compiled empty policy: the prefix, the frame and the padding, the
 * checksum, and the sealed state last. */
static inline bool
l3b_service_policy_write(
	struct l3b_service_policy_v1 *policy,
	uint64_t record_bytes,
	const struct l3b_service_policy_fields *fields
) {
	if (policy == NULL || fields == NULL || fields->allocation == 0 ||
	    fields->operation == 0 || fields->service_incarnation == 0 ||
	    fields->frame == NULL || fields->frame_bytes == 0 ||
	    __atomic_load_n(&policy->record.state, __ATOMIC_SEQ_CST) !=
		    L3B_OBJECT_BUILDING) {
		return false;
	}
	uint64_t expected = 0;
	if (!l3b_service_policy_geometry(fields->frame_bytes, &expected) ||
	    expected != record_bytes) {
		return false;
	}
	uint8_t *bytes = (uint8_t *)policy;
	memset(bytes, 0, record_bytes);
	policy->record.allocation.identity = fields->allocation;
	policy->record.format = L3B_SERVICE_POLICY_RECORD_FORMAT;
	policy->record.bytes = (uint32_t)record_bytes;
	policy->record.operation = fields->operation;
	policy->service_incarnation = fields->service_incarnation;
	policy->frame_bytes = (uint32_t)fields->frame_bytes;
	policy->rule_count = 0;
	memcpy(policy->frame, fields->frame, fields->frame_bytes);
	policy->checksum = 0;
	policy->checksum = l3b_service_policy_checksum(
		bytes,
		record_bytes,
		offsetof(struct l3b_service_policy_v1, checksum),
		offsetof(struct l3b_service_policy_v1, record.state)
	);
	__atomic_store_n(
		&policy->record.state, L3B_OBJECT_SEALED, __ATOMIC_RELEASE
	);

	return true;
}

struct l3b_policy_counters_fields {
	uint64_t allocation;
	uint64_t operation;
	uint64_t service_incarnation;
	struct l3b_allocation_ref policy;
	struct l3b_allocation_ref roster;
	uint64_t dp_incarnation;
	uint64_t epoch;
	const struct l3b_policy_counter_row *rows;
	uint64_t worker_count;
};

/* Write the catalogue that binds the policy to one roster. The rows are the
 * worker and journal pairs in the order the roster names them. */
static inline bool
l3b_policy_counters_write(
	struct l3b_policy_counters_v1 *counters,
	uint64_t record_bytes,
	const struct l3b_policy_counters_fields *fields
) {
	if (counters == NULL || fields == NULL || fields->allocation == 0 ||
	    fields->operation == 0 || fields->service_incarnation == 0 ||
	    fields->policy.location == 0 || fields->policy.identity == 0 ||
	    fields->roster.location == 0 || fields->roster.identity == 0 ||
	    fields->dp_incarnation == 0 || fields->epoch == 0 ||
	    fields->rows == NULL || fields->worker_count == 0 ||
	    __atomic_load_n(&counters->record.state, __ATOMIC_SEQ_CST) !=
		    L3B_OBJECT_BUILDING) {
		return false;
	}
	uint64_t expected = 0;
	if (!l3b_policy_counters_geometry(fields->worker_count, &expected) ||
	    expected != record_bytes) {
		return false;
	}
	uint8_t *bytes = (uint8_t *)counters;
	memset(bytes, 0, record_bytes);
	counters->record.allocation.identity = fields->allocation;
	counters->record.format = L3B_POLICY_COUNTERS_RECORD_FORMAT;
	counters->record.bytes = (uint32_t)record_bytes;
	counters->record.operation = fields->operation;
	counters->service_incarnation = fields->service_incarnation;
	counters->policy = fields->policy;
	counters->roster = fields->roster;
	counters->dp_incarnation = fields->dp_incarnation;
	counters->epoch = fields->epoch;
	counters->worker_count = (uint32_t)fields->worker_count;
	counters->words_per_worker = 1;
	for (uint64_t row = 0; row < fields->worker_count; ++row) {
		counters->rows[row] = fields->rows[row];
	}
	counters->checksum = 0;
	counters->checksum = l3b_service_policy_checksum(
		bytes,
		record_bytes,
		offsetof(struct l3b_policy_counters_v1, checksum),
		offsetof(struct l3b_policy_counters_v1, record.state)
	);
	__atomic_store_n(
		&counters->record.state, L3B_OBJECT_SEALED, __ATOMIC_RELEASE
	);

	return true;
}
