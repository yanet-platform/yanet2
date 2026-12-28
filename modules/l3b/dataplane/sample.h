#pragma once

#include "objects/l3b/dataplane/clock.h"
#include "process.h"

// Match the writer's aligned stores without taking a packet's bucket lock.
static inline void
l3b_sample_words(void *dst, const void *src, size_t size) {
	typedef uint64_t word_t __attribute__((may_alias));
	for (size_t i = 0; i < size / sizeof(word_t); ++i) {
		((word_t *)dst)[i] = __atomic_load_n(
			(const word_t *)src + i, __ATOMIC_RELAXED
		);
	}
}

static inline bool
l3b_sample_key(
	fwmap_t *layer, uint32_t idx, struct l3s_key *key, uint64_t *version
) {
	struct l3s_value *value =
		(struct l3s_value *)fwmap_get_value(layer, idx);
	*version = __atomic_load_n(&value->sequence, __ATOMIC_ACQUIRE);
	if (*version & 1) {
		return false;
	}
	if (!*version) {
		return true;
	}
	l3b_sample_words(key, fwmap_get_key(layer, idx), sizeof(*key));
	__atomic_thread_fence(__ATOMIC_ACQUIRE);
	return *version == __atomic_load_n(&value->sequence, __ATOMIC_RELAXED);
}

struct l3b_scan {
	struct virtual_service *service;
	fwtable_t *table;
	fwmap_t *front;
	fwmap_t *back;
	struct l3b_sample *slot;
	uint64_t worker;
	uint64_t now_ms;
	uint16_t workers;
};

static inline bool
l3b_sample_candidate(struct l3b_scan *scan, fwmap_t *layer, uint32_t idx) {
	struct l3s_key key;
	uint64_t version;
	if (!l3b_sample_key(layer, idx, &key, &version)) {
		return false;
	}
	if (!version) {
		return true;
	}
	if (key.family != 4 && key.family != 6) {
		return false;
	}
	struct l3s_value *candidate =
		(struct l3s_value *)fwmap_get_value(layer, idx);
#ifdef YANET_DATAPLANE_UT
	dataplane_ut_checkpoint();
#endif
	struct l3s_value pinned;
	l3b_sample_words(
		&pinned, candidate, offsetof(struct l3s_value, sequence)
	);
	__atomic_thread_fence(__ATOMIC_ACQUIRE);
	if (version !=
	    __atomic_load_n(&candidate->sequence, __ATOMIC_RELAXED)) {
		return false;
	}
	if (pinned.suppressed || pinned.expires_at <= scan->now_ms) {
		return true;
	}
	// Each physical slot has one writer. Publish its immutable key through
	// a one-based index so contenders never wait for a stalled worker.
	struct l3s_key *seen = ADDR_OF(&scan->slot->seen);
	uint32_t *positions = ADDR_OF(&scan->slot->positions);
	uint32_t offset = idx;
	if (layer == scan->back) {
		offset += scan->front->index_size;
	}
	seen[offset] = key;
	uint64_t size = 2 * scan->slot->capacity;
	uint64_t pos = fwmap_hash_fnv1a(&key, sizeof(key), 0) % size;
	for (uint64_t probes = 0;; ++probes) {
		if (probes >= size) {
			return false;
		}
		uint32_t prior = 0;
		if (__atomic_compare_exchange_n(
			    &positions[pos],
			    &prior,
			    offset + 1,
			    false,
			    __ATOMIC_ACQ_REL,
			    __ATOMIC_ACQUIRE
		    )) {
			break;
		}
		if (!prior || prior > scan->slot->capacity) {
			return false;
		}
		if (!memcmp(&seen[prior - 1], &key, sizeof(key))) {
			return true;
		}
		pos = (pos + 1) % size;
	}
	int real = l3b_real_by_destination(scan->service, &pinned);
	if (real >= 0 && l3b_real_is_ready(scan->service, real, scan->now_ms)) {
		uint64_t *counts = ADDR_OF(&scan->slot->counts);
		counts[real]++;
	}
	return true;
}

static inline bool
l3b_sample_layers(struct l3b_scan *scan) {
	struct l3b_sample *slot = scan->slot;
	if (!l3b_now_ms(&slot->started_ms)) {
		return false;
	}
	scan->front = ATOMIC_ADDR_OF(&scan->table->head);
	if (!scan->front) {
		return false;
	}
	scan->back = ATOMIC_ADDR_OF(&scan->front->next);
	uint64_t slots = scan->front->index_size;
	if (scan->back) {
		slots += scan->back->index_size;
	}
	if (slots > slot->capacity || !ADDR_OF(&slot->seen) ||
	    !ADDR_OF(&slot->positions)) {
		return false;
	}
	if (scan->service->real_server_count) {
		memset(ADDR_OF(&slot->counts),
		       0,
		       scan->service->real_server_count * sizeof(uint64_t));
	}
	// A promotion suppresses the old copy before publishing the new one.
	// Visit back first so a racing promotion cannot move behind the scan.
	// While both layers exist, a single worker maintains that ordering.
	if (slot->has_back && scan->worker != 0) {
		return l3b_now_ms(&slot->completed_ms);
	}
	if (!!scan->back != slot->has_back) {
		return false;
	}
	uint64_t workers = slot->has_back ? 1 : scan->workers;
	fwmap_t *layers[] = {scan->back, scan->front};
	for (unsigned n = scan->back ? 0 : 1; n < 2; ++n) {
		for (uint64_t idx = scan->worker; idx < layers[n]->index_size;
		     idx += workers) {
			unsigned retries = 3;
			while (!l3b_sample_candidate(scan, layers[n], idx)) {
				if (!retries--) {
					return false;
				}
			}
		}
	}
	return scan->front == ATOMIC_ADDR_OF(&scan->table->head) &&
	       scan->back == ATOMIC_ADDR_OF(&scan->front->next) &&
	       l3b_now_ms(&slot->completed_ms);
}

static void
l3b_sample_request(struct object_ectx *context, uint64_t generation) {
	struct l3b_virtual_service_object *object = container_of(
		context->abs_cp_object,
		struct l3b_virtual_service_object,
		cp_object
	);
	if (context->worker_idx >= object->sample_count) {
		return;
	}
	struct l3b_sample *slots = ADDR_OF(&object->samples);
	struct l3b_sample *slot = &slots[context->worker_idx];
	uint64_t ticket = __atomic_load_n(&slot->ticket, __ATOMIC_ACQUIRE);
	// Requested, running, complete, canceled share one atomic serial.
	if (!ticket || (ticket & 3) != 0 ||
	    !__atomic_compare_exchange_n(
		    &slot->ticket,
		    &ticket,
		    ticket + 1,
		    false,
		    __ATOMIC_ACQ_REL,
		    __ATOMIC_RELAXED
	    )) {
		return;
	}
	struct l3b_session_table_object *table =
		ADDR_OF(&object->virtual_service.session_table);
	struct agent *owner = ADDR_OF(&object->cp_object.entity.agent);
	struct dp_config *config = ADDR_OF(&owner->dp_config);
	struct dp_worker **workers = ADDR_OF(&config->workers);
	struct dp_worker *worker = ADDR_OF(&workers[context->worker_idx]);
	struct l3b_scan scan = {
		.service = &object->virtual_service,
		.table = &table->table,
		.slot = slot,
		.worker = context->worker_idx,
		.now_ms = worker->current_time / 1000000,
		.workers = object->sample_count
	};
	slot->valid =
		slot->generation == generation && l3b_sample_layers(&scan);
	__atomic_store_n(&slot->ticket, ticket + 2, __ATOMIC_RELEASE);
}
