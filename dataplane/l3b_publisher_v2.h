#pragma once

#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>

#include "l3b_dataplane_layout_digest.h"
#include "l3b_guest.h"
#include "lib/logging/log.h"
#include "objects/l3b/api/l3b_backing_linux.h"
#include "objects/l3b/api/l3b_guest_profile.h"
#include "objects/l3b/api/l3b_instance_profile.h"
#include "objects/l3b/api/l3b_module_config_v2.h"
#include "objects/l3b/api/l3b_publisher_v2_local_profile.h"
#include "objects/l3b/api/l3b_publisher_v2_ready.h"
#include "objects/l3b/api/l3b_receipts.h"
#include "objects/l3b/api/l3b_service_policy.h"
#include "objects/l3b/api/l3b_session_front_v2.h"
#include "objects/l3b/api/l3b_writer.h"

/* The v2 launch envelope, in the same fifteen-field form the control plane
 * reads. Both participants rebuild the exact profile from these bytes, and both
 * compare it against the mapping they receive.
 *
 * The last field is the protected worker composition: it sizes block 7, so it
 * is part of the profile, and the dataplane refuses a launch whose composition
 * is not the one its own sealed config declares. */
#define L3B_PUBLISHER_V2_LAUNCH_ENV "YANET_L3B_PUBLISHER_V2_LAUNCH"
#define L3B_PUBLISHER_V2_BLOCKS 14u
#define L3B_PUBLISHER_V2_FIELDS 15u

struct l3b_publisher_v2_launch {
	uint64_t epoch;
	uint64_t instance;
	uint32_t participants;
	uint32_t guards;
	struct l3b_block11_capacity receipts;
	struct l3b_block12_capacity writer;
	uint32_t workers;
};

/* Parse one decimal field; refuses an empty field, a sign and an overflow. */
static inline bool
l3b_publisher_v2_field(const char **cursor, uint64_t *value) {
	const char *at = *cursor;
	if (*at < '0' || *at > '9') {
		return false;
	}
	uint64_t parsed = 0;
	while (*at >= '0' && *at <= '9') {
		const uint64_t digit = (uint64_t)(*at - '0');
		if (parsed > (UINT64_MAX - digit) / 10) {
			return false;
		}
		parsed = parsed * 10 + digit;
		++at;
	}
	*value = parsed;
	*cursor = at;

	return true;
}

/* Parse the whole envelope; a trailing byte is a refusal, not a partial read.
 */
static inline bool
l3b_publisher_v2_parse_launch(
	const char *value, struct l3b_publisher_v2_launch *launch
) {
	if (value == NULL || launch == NULL || value[0] == '\0') {
		return false;
	}
	uint64_t fields[L3B_PUBLISHER_V2_FIELDS];
	const char *cursor = value;
	for (size_t index = 0; index < L3B_PUBLISHER_V2_FIELDS; ++index) {
		if (!l3b_publisher_v2_field(&cursor, &fields[index])) {
			return false;
		}
		if (index + 1 < L3B_PUBLISHER_V2_FIELDS) {
			if (*cursor != ':') {
				return false;
			}
			++cursor;
		}
	}
	if (*cursor != '\0' || fields[0] == 0 || fields[1] == 0 ||
	    fields[2] == 0 || fields[2] > UINT32_MAX || fields[3] == 0 ||
	    fields[3] > UINT32_MAX || fields[14] == 0 ||
	    fields[14] > UINT32_MAX) {
		return false;
	}
	// The guard extent is a function of the composition, so a launch that
	// names another number is refused by value and not only because it is
	// nonzero.
	if (fields[3] != l3b_publisher_v2_guards((uint32_t)fields[14])) {
		return false;
	}
	*launch = (struct l3b_publisher_v2_launch){
		.epoch = fields[0],
		.instance = fields[1],
		.participants = (uint32_t)fields[2],
		.guards = (uint32_t)fields[3],
		.receipts =
			{
				.mutation_slots = fields[4],
				.epoch_recoveries = fields[5],
			},
		.writer =
			{
				.permit_capacity = fields[6],
				.mutation_slots = fields[7],
				.target_heads = fields[8],
				.health_assignments = fields[9],
				.health_streams = fields[10],
				.health_checkers = fields[11],
				.health_outcomes = fields[12],
				.health_obligations = fields[13],
			},
		.workers = (uint32_t)fields[14],
	};

	return true;
}

/* Build the same 14-block profile the control plane and the supervisor build.
 *
 * Block 7 is sized from the launch composition rather than from the guest
 * bootstrap size: the roster has a 48-byte header plus a 24-byte row and an
 * 8-byte launch-state cell per worker, so a fixed guest block cannot hold even
 * one worker.
 */
static inline bool
l3b_publisher_v2_profile(
	const struct l3b_publisher_v2_launch *launch,
	struct l3b_instance_profile *profile,
	struct l3b_layout_extent *blocks
) {
	struct l3b_block11_layout receipts;
	if (launch == NULL || profile == NULL || blocks == NULL ||
	    launch->workers == 0 ||
	    !l3b_block11_layout(&launch->receipts, &receipts)) {
		return false;
	}
	const uint64_t writer_bytes = l3b_writer_arena_bytes(&launch->writer);
	const uint32_t front_bytes =
		l3b_session_front_local_block_bytes(launch->workers);
	if (writer_bytes == 0 || receipts.total_bytes == 0 ||
	    front_bytes == 0) {
		return false;
	}
	// One set of block sizes drives both the block table and the payload:
	// the profile is the extents it declares, so the total is their sum,
	// not a second guess at the same numbers.
	uint64_t payload_bytes = 0;
	const uint64_t roster_bytes =
		l3b_publisher_v2_roster_bytes(launch->workers);
	for (size_t index = 0; index < L3B_PUBLISHER_V2_BLOCKS; ++index) {
		uint64_t bytes = L3B_GUEST_BLOCK_BYTES;
		if (index == L3B_PUBLISHER_V2_SNAPSHOT_BLOCK_A ||
		    index == L3B_PUBLISHER_V2_SNAPSHOT_BLOCK_B) {
			bytes = L3B_PUBLISHER_V2_SNAPSHOT_BYTES;
		} else if (index == L3B_PUBLISHER_V2_READY_BLOCK) {
			bytes = roster_bytes;
		} else if (index == 11) {
			bytes = receipts.total_bytes;
		} else if (index == 12) {
			bytes = writer_bytes;
		} else if (index == L3B_SERVICE_BLOCK) {
			bytes = L3B_V2_LOCAL_SERVICE_BYTES;
		} else if (index == L3B_VS_BLOCK) {
			bytes = L3B_V2_LOCAL_VS_BYTES;
		} else if (index == L3B_VS_PAYLOAD_BLOCK) {
			bytes = L3B_V2_LOCAL_PAYLOAD_BYTES;
		} else if (index == L3B_MODULE_CONFIG_BLOCK) {
			bytes = L3B_MODULE_CONFIG_LOCAL_BLOCK_BYTES;
		} else if (index == L3B_SESSION_FRONT_BLOCK) {
			bytes = front_bytes;
		} else if (
			index == L3B_SERVICE_POLICY_BLOCK ||
			index == L3B_POLICY_COUNTERS_BLOCK
		) {
			bytes = L3B_SERVICE_POLICY_BLOCK_BYTES;
		}
		if (payload_bytes > UINT64_MAX - bytes) {
			return false;
		}
		payload_bytes += bytes;
	}
	const uint8_t digest[] = L3B_DATAPLANE_LAYOUT_DIGEST;
	_Static_assert(
		sizeof(digest) == L3B_LAYOUT_DIGEST_BYTES, "layout digest size"
	);
	const struct l3b_instance_capacity capacity = {
		.participants = launch->participants,
		.guards = launch->guards,
		.blocks = L3B_PUBLISHER_V2_BLOCKS,
		.payload_bytes = payload_bytes,
		.claims_per_participant = L3B_PUBLISHER_V2_BLOCKS,
	};
	if (!l3b_instance_profile_make(
		    profile, launch->instance, digest, capacity
	    )) {
		return false;
	}
	uint64_t offset = profile->layout.pools.offset;
	for (size_t index = 0; index < L3B_PUBLISHER_V2_BLOCKS; ++index) {
		uint64_t bytes = L3B_GUEST_BLOCK_BYTES;
		// The same sizes the payload above was summed from.
		if (index == L3B_PUBLISHER_V2_SNAPSHOT_BLOCK_A ||
		    index == L3B_PUBLISHER_V2_SNAPSHOT_BLOCK_B) {
			bytes = L3B_PUBLISHER_V2_SNAPSHOT_BYTES;
		} else if (index == L3B_PUBLISHER_V2_READY_BLOCK) {
			bytes = roster_bytes;
		} else if (index == 11) {
			bytes = receipts.total_bytes;
		} else if (index == 12) {
			bytes = writer_bytes;
		} else if (index == L3B_SERVICE_BLOCK) {
			bytes = L3B_V2_LOCAL_SERVICE_BYTES;
		} else if (index == L3B_VS_BLOCK) {
			bytes = L3B_V2_LOCAL_VS_BYTES;
		} else if (index == L3B_VS_PAYLOAD_BLOCK) {
			bytes = L3B_V2_LOCAL_PAYLOAD_BYTES;
		} else if (index == L3B_MODULE_CONFIG_BLOCK) {
			bytes = L3B_MODULE_CONFIG_LOCAL_BLOCK_BYTES;
		} else if (index == L3B_SESSION_FRONT_BLOCK) {
			bytes = front_bytes;
		} else if (
			index == L3B_SERVICE_POLICY_BLOCK ||
			index == L3B_POLICY_COUNTERS_BLOCK
		) {
			bytes = L3B_SERVICE_POLICY_BLOCK_BYTES;
		}
		blocks[index] = (struct l3b_layout_extent){
			.offset = offset,
			.bytes = bytes,
		};
		offset += bytes;
	}

	return true;
}

/* Report whether this process was launched as a v2 member. */
static inline bool
l3b_publisher_v2_requested(void) {
	return getenv(L3B_PUBLISHER_V2_LAUNCH_ENV) != NULL;
}

/* The live dataplane participant of a v2 cohort.
 *
 * The enrollment and the mapping stay for the whole process lifetime: the
 * writer opens its admission only after this slot is enrolled, and a
 * participant that unenrolled after a handshake would leave the cohort looking
 * complete while the reader is gone. */
struct l3b_publisher_v2_participant_state {
	bool attached;
	struct l3b_instance_view view;
	/* The profile this process attached with, kept for the roster binding
	 * check after the attach call returned. */
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[L3B_PUBLISHER_V2_BLOCKS];
	struct l3b_enrollment_slot *slot;
	uint64_t mapping_bytes;
	uint64_t epoch;
	uint64_t incarnation;
	struct l3b_publisher_v2_roster *roster;
	uint64_t roster_bytes;
	uint32_t workers;
};

static struct l3b_publisher_v2_participant_state l3b_publisher_v2_participant;

// The worker composition of this launch, reported by the config before the
// participant attaches. The roster is sized and claimed from it.
static uint32_t l3b_publisher_v2_composition;

static inline void
l3b_publisher_v2_compose(uint32_t workers) {
	l3b_publisher_v2_composition = workers;
}

// The roster of the attached participant, for the worker threads that mark
// themselves in it.
static inline struct l3b_publisher_v2_roster *
l3b_publisher_v2_roster_record(void) {
	return l3b_publisher_v2_participant.roster;
}

static inline uint32_t
l3b_publisher_v2_roster_workers(void) {
	return l3b_publisher_v2_participant.workers;
}

/*
 * Attach the dataplane participant of a v2 cohort.
 *
 * The roster slot is the dataplane's, the epoch and the profile come from the
 * envelope, and the mapping is compared against the locally rebuilt profile
 * before the slot is entered. A broken envelope fails closed: there is no
 * fallback to the guest bootstrap.
 *
 * The enrollment and the mapping are kept until l3b_publisher_v2_shutdown,
 * which runs after the workers stop. The control plane opens the writer only
 * after this slot is enrolled (the supervisor waits for that before starting
 * it), so the cohort is complete before admission rather than after it.
 */
static inline bool
l3b_publisher_v2_bootstrap(void) {
	const char *value = getenv(L3B_PUBLISHER_V2_LAUNCH_ENV);
	if (value == NULL) {
		return true;
	}
	if (getenv(L3B_GUEST_INSTANCE_ENV) != NULL) {
		LOG(ERROR,
		    "l3b guest and publisher_v2 launches are mutually "
		    "exclusive");
		return false;
	}
	struct l3b_publisher_v2_launch launch;
	if (!l3b_publisher_v2_parse_launch(value, &launch)) {
		LOG(ERROR, "invalid l3b publisher_v2 launch envelope");
		return false;
	}
	// The composition in the envelope was read from the sealed config by
	// the supervisor; the running dataplane has parsed the same config, so
	// a different number means the two are not looking at one launch.
	if (l3b_publisher_v2_composition != launch.workers) {
		LOG(ERROR,
		    "l3b publisher_v2 launch names %u workers, the config "
		    "declares %u",
		    launch.workers,
		    l3b_publisher_v2_composition);
		return false;
	}
	const uint64_t incarnation =
		l3b_guest_parse_id(getenv(L3B_PARTICIPANT_INCARNATION_ENV));
	if (incarnation == 0) {
		return false;
	}
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[L3B_PUBLISHER_V2_BLOCKS];
	if (!l3b_publisher_v2_profile(&launch, &profile, blocks)) {
		LOG(ERROR, "l3b publisher_v2 launch has no valid profile");
		return false;
	}
	const int fd = l3b_receive_backing(3);
	if (fd < 0) {
		return false;
	}
	const struct l3b_instance_view view =
		l3b_instance_attach_profiled(fd, &profile, blocks);
	close(fd);
	if (view.layout == NULL) {
		return false;
	}
	struct l3b_enrollment_slot *slot = l3b_instance_enter(
		&view, L3B_GUEST_DATAPLANE_SLOT, launch.epoch, incarnation
	);
	if (slot == NULL) {
		munmap((void *)view.layout, profile.mapping_bytes);
		return false;
	}
	if (l3b_gate_open_epoch(&view.authority->gate) != launch.epoch) {
		l3b_enrollment_leave(slot);
		munmap((void *)view.layout, profile.mapping_bytes);
		LOG(ERROR, "l3b publisher_v2 dataplane epoch is not open");
		return false;
	}
	const struct l3b_layout_extent roster_extent =
		blocks[L3B_PUBLISHER_V2_READY_BLOCK];
	// The launch's own composition, already proved equal to this config's:
	// the profile sized block 7 from the same number.
	const uint32_t workers = launch.workers;
	const uint64_t needed = l3b_publisher_v2_roster_bytes(workers);
	if (workers == 0 || roster_extent.bytes < needed ||
	    roster_extent.offset > profile.mapping_bytes ||
	    needed > profile.mapping_bytes - roster_extent.offset) {
		l3b_enrollment_leave(slot);
		munmap((void *)view.layout, profile.mapping_bytes);
		LOG(ERROR,
		    "l3b publisher_v2 roster block holds %llu bytes, the "
		    "composition needs %llu",
		    (unsigned long long)roster_extent.bytes,
		    (unsigned long long)needed);
		return false;
	}
	// The claim publishes the exact composition before any worker exists.
	// It is the existing block claim at the block's base offset, taken by
	// this dataplane slot; a worker that is not in the composition cannot
	// mark itself, and a launch is never admitted on a roster of a
	// different epoch or incarnation.
	struct l3b_publisher_v2_roster *roster = l3b_publisher_v2_roster_claim(
		&view,
		&profile,
		blocks,
		L3B_GUEST_DATAPLANE_SLOT,
		launch.epoch,
		incarnation,
		workers
	);
	if (roster == NULL) {
		l3b_enrollment_leave(slot);
		munmap((void *)view.layout, profile.mapping_bytes);
		LOG(ERROR, "l3b publisher_v2 roster is already claimed");
		return false;
	}
	l3b_publisher_v2_participant =
		(struct l3b_publisher_v2_participant_state){
			.attached = true,
			.view = view,
			.slot = slot,
			.mapping_bytes = profile.mapping_bytes,
			.epoch = launch.epoch,
			.incarnation = incarnation,
			.roster = roster,
			.roster_bytes = roster_extent.bytes,
			.workers = workers,
		};
	// The profile and the block table outlive the attach call: the roster
	// binding check reads them again when readiness is published.
	l3b_publisher_v2_participant.profile = profile;
	memcpy(l3b_publisher_v2_participant.blocks,
	       blocks,
	       sizeof(l3b_publisher_v2_participant.blocks));
	LOG(INFO, "attached l3b publisher_v2 dataplane authority");

	return true;
}

/*
 * Publish that this participant's workers are running.
 *
 * The state is written before the magic, so a reader never sees the magic with
 * a half-written epoch or incarnation. It runs after dataplane_start succeeded,
 * never on the init/start failure path.
 */
static inline bool
l3b_publisher_v2_ready(void) {
	if (!l3b_publisher_v2_participant.attached ||
	    l3b_publisher_v2_participant.roster == NULL) {
		return true;
	}
	// Nothing is published here: every row in the roster is written by the
	// worker it names, so readiness is the composition being complete, not
	// a process-wide claim.
	if (!l3b_publisher_v2_roster_bound(
		    l3b_publisher_v2_participant.roster,
		    &l3b_publisher_v2_participant.view,
		    &l3b_publisher_v2_participant.profile,
		    l3b_publisher_v2_participant.blocks,
		    l3b_publisher_v2_participant.epoch,
		    l3b_publisher_v2_participant.incarnation
	    ) ||
	    !l3b_publisher_v2_roster_running(
		    l3b_publisher_v2_participant.roster,
		    l3b_publisher_v2_participant.roster_bytes,
		    l3b_publisher_v2_participant.epoch,
		    l3b_publisher_v2_participant.incarnation
	    )) {
		LOG(ERROR,
		    "l3b publisher_v2 roster is not complete after start");
		return false;
	}
	LOG(INFO, "l3b publisher_v2 roster is complete");

	return true;
}

/*
 * Release the dataplane participant after the workers stopped.
 *
 * The slot is left first and the mapping is released second, so nothing reads a
 * mapping whose roster entry is already gone. A participant that was never
 * attached is not an error.
 */
static inline bool
l3b_publisher_v2_shutdown(void) {
	if (!l3b_publisher_v2_participant.attached) {
		return true;
	}
	struct l3b_enrollment_slot *slot = l3b_publisher_v2_participant.slot;
	const struct l3b_instance_view view = l3b_publisher_v2_participant.view;
	const uint64_t mapping_bytes =
		l3b_publisher_v2_participant.mapping_bytes;
	// The drain is not recorded here: each worker recorded its own row
	// before its thread returned, and a participant that never started one
	// records no completion either.
	l3b_publisher_v2_participant =
		(struct l3b_publisher_v2_participant_state){0};
	if (slot != NULL) {
		l3b_enrollment_leave(slot);
	}
	if (munmap((void *)view.layout, mapping_bytes) != 0) {
		LOG(ERROR,
		    "failed to release the l3b publisher_v2 dataplane "
		    "authority");
		return false;
	}
	LOG(INFO, "released l3b publisher_v2 dataplane authority");

	return true;
}
