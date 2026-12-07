#pragma once

#include <inttypes.h>
#include <stdlib.h>
#include <time.h>

#include "l3b_dataplane_layout_digest.h"
#include "lib/logging/log.h"
#include "modules/l3b/dataplane/l3b_backing_linux.h"
#include "modules/l3b/dataplane/l3b_catalogue.h"
#include "modules/l3b/dataplane/l3b_guest_profile.h"
#include "modules/l3b/dataplane/l3b_instance_profile.h"

static inline uint64_t
l3b_guest_parse_id(const char *value) {
	if (value == NULL || value[0] < '0' || value[0] > '9') {
		return 0;
	}
	char *end;
	errno = 0;
	_Static_assert(UINTMAX_MAX == UINT64_MAX, "guest identifier width");
	const uintmax_t id = strtoumax(value, &end, 10);
	return *end == '\0' && errno == 0 ? id : 0;
}

/* Wait only during opt-in startup, while the controlplane publishes once. */
static inline bool
l3b_guest_read_catalogue(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks
) {
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	struct l3b_root_guard *guard = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_ROSTER,
		profile->layout.roster.offset +
			L3B_GUEST_DATAPLANE_GUARD * sizeof(*guard),
		sizeof(*guard),
		_Alignof(struct l3b_root_guard)
	);
	const struct timespec delay = {.tv_nsec = 25000000};
	for (unsigned attempt = 0; attempt < 400; ++attempt) {
		if (l3b_gate_open_epoch(&view->authority->gate) !=
		    L3B_GUEST_EPOCH) {
			return false;
		}
		const struct l3b_catalogue_read read =
			l3b_catalogue_acquire_once(
				pool, &view->authority->catalogue, guard
			);
		if (read.result == L3B_ROOT_ACQUIRED) {
			const bool empty =
				read.ref.location == blocks[0].offset &&
				read.catalogue->count == 0 &&
				read.catalogue->descriptor.predecessor
						.location == 0 &&
				read.catalogue->descriptor.predecessor
						.identity == 0;
			l3b_root_guard_release(guard);
			return empty &&
			       l3b_gate_open_epoch(&view->authority->gate) ==
				       L3B_GUEST_EPOCH;
		}
		if ((read.result != L3B_ROOT_EMPTY &&
		     read.result != L3B_ROOT_RETRY) ||
		    nanosleep(&delay, NULL) != 0) {
			return false;
		}
	}
	return false;
}

static inline bool
l3b_guest_bootstrap(void) {
	const char *value = getenv(L3B_GUEST_INSTANCE_ENV);
	if (value == NULL) {
		return true;
	}
	const uint64_t instance = l3b_guest_parse_id(value);
	const uint64_t incarnation =
		l3b_guest_parse_id(getenv(L3B_PARTICIPANT_INCARNATION_ENV));
	if (instance == 0 || incarnation == 0) {
		return false;
	}
	const uint8_t digest[] = L3B_DATAPLANE_LAYOUT_DIGEST;
	_Static_assert(
		sizeof(digest) == L3B_LAYOUT_DIGEST_BYTES, "layout digest size"
	);
	struct l3b_instance_profile profile;
	const struct l3b_instance_capacity capacity = {
		.participants = L3B_GUEST_PARTICIPANTS,
		.guards = L3B_GUEST_GUARDS,
		.blocks = L3B_GUEST_BLOCKS,
		.payload_bytes = L3B_GUEST_BLOCKS * L3B_GUEST_BLOCK_BYTES,
		.claims_per_participant = L3B_GUEST_CLAIMS_PER_PARTICIPANT,
	};
	if (!l3b_instance_profile_make(&profile, instance, digest, capacity)) {
		return false;
	}
	struct l3b_layout_extent blocks[L3B_GUEST_BLOCKS];
	for (size_t index = 0; index < L3B_GUEST_BLOCKS; ++index) {
		blocks[index] = (struct l3b_layout_extent){
			.offset = profile.layout.pools.offset +
				  index * L3B_GUEST_BLOCK_BYTES,
			.bytes = L3B_GUEST_BLOCK_BYTES,
		};
	}
	const int fd = l3b_receive_backing(3);
	if (fd < 0) {
		return false;
	}
	const struct l3b_instance_view view =
		l3b_instance_attach_profiled(fd, &profile, blocks);
	close(fd);
	struct l3b_enrollment_slot *slot = l3b_instance_enter(
		&view, L3B_GUEST_DATAPLANE_SLOT, L3B_GUEST_EPOCH, incarnation
	);
	if (slot == NULL) {
		if (view.layout != NULL) {
			munmap((void *)view.layout, profile.mapping_bytes);
		}
		return false;
	}
	const bool read = l3b_guest_read_catalogue(&view, &profile, blocks);
	l3b_enrollment_leave(slot);
	if (munmap((void *)view.layout, profile.mapping_bytes) != 0) {
		LOG(ERROR, "failed to unmap l3b guest dataplane authority");
		return false;
	}
	if (!read) {
		LOG(ERROR,
		    "l3b guest dataplane did not read the bootstrap catalogue");
		return false;
	}
	LOG(INFO, "attached l3b guest dataplane authority");
	LOG(INFO, "dataplane read empty l3b guest catalogue");
	return true;
}
