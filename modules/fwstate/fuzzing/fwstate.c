#include <netinet/in.h>
#include <stdatomic.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include <rte_byteorder.h>
#include <rte_cycles.h>
#include <rte_ether.h>
#include <rte_ip.h>
#include <rte_udp.h>

#include "lib/counters/counters.h"
#include "lib/dataplane/time/clock.h"
#include "lib/fwstate/stash.h"
#include "lib/fwstate/types.h"
#include "lib/statemap/fwtable.h"
#include "modules/fwstate/dataplane/config.h"
#include "modules/fwstate/dataplane/dataplane.h"
#include "objects/fwstate/api/fwstate_map_v4_object.h"
#include "objects/fwstate/api/fwstate_map_v6_object.h"
#include "tests/fwstate/fwmap_fixture.h"

#include "lib/fuzzing/fuzzing.h"

// Forward declaration of DPDK internal function
extern void
set_tsc_freq(void);

static struct fuzzing_params fuzz_params = {0};

// Both families use the same prepared views as worker contexts.
static struct fwstate_map_v4_object fuzz_map_v4;
static struct fwstate_map_v6_object fuzz_map_v6;
static struct object_ectx fuzz_object_ectxs[2];
static struct module_object_link_ectx fuzz_object_links[2];

// Records each stand-in map stashes per round; below the nine frames a
// 512-byte sync input carries, so the full-slot path is reachable.
#define FUZZ_STASH_CAPACITY 4

// Static one-worker stash slots and records of the stand-in maps and the
// context's prepared buffer, so the handler's stash path runs without
// arena allocations.
static struct fwstate_stash_slot fuzz_slot_v4;
static struct fwstate_stash_slot fuzz_slot_v6;
static struct fwstate_sync_record fuzz_records_v4[FUZZ_STASH_CAPACITY]
	__attribute__((__aligned__(64)));
static struct fwstate_sync_record fuzz_records_v6[FUZZ_STASH_CAPACITY]
	__attribute__((__aligned__(64)));
static struct fwstate_prepared fuzz_prepared;
// Stand-in generation holding the context as its only worker's.
static struct cp_config_gen fuzz_gen;
static struct config_gen_ectx fuzz_gen_ectx;
static struct config_gen_ectx *fuzz_gen_ectx_ptr;
static struct fwstate_stash_position fuzz_positions[1];
static uint64_t fuzz_iterations;

// Point a stand-in map's stash at one static worker slot and its records.
static void
fwstate_fuzz_stash_init(
	struct fwstate_stash *stash,
	struct fwstate_stash_slot *slot,
	struct fwstate_sync_record *records
) {
	memset(slot, 0, sizeof(*slot));
	memset(records, 0, sizeof(*records) * FUZZ_STASH_CAPACITY);
	SET_OFFSET_OF(&slot->buffer, (void *)records);
	stash->worker_count = 1;
	stash->size = sizeof(*records) * FUZZ_STASH_CAPACITY;
	SET_OFFSET_OF(&stash->slots, slot);
}

// The fuzzer has no per-target teardown hook. Release its arena at exit.
static void
fwstate_fuzz_cleanup(void) {
	if (fuzz_params.cp_module == NULL) {
		return;
	}

	struct fwstate_module_config *config =
		(struct fwstate_module_config *)fuzz_params.cp_module;
	struct memory_context *ctx = &config->cp_module.entity.memory_context;

	struct fwstate_sync_endpoint *endpoints =
		ADDR_OF(&config->sync_config.endpoints);
	if (endpoints != NULL) {
		memory_bfree(
			ctx,
			endpoints,
			sizeof(struct fwstate_sync_endpoint) *
				config->sync_config.endpoint_count
		);
	}
	struct fwstate_sync_listen_endpoint *listeners =
		ADDR_OF(&config->sync_config.listeners);
	if (listeners != NULL) {
		memory_bfree(
			ctx,
			listeners,
			sizeof(struct fwstate_sync_listen_endpoint) *
				config->sync_config.listener_count
		);
	}

	struct counter_storage *counter_storage =
		ADDR_OF(&fuzz_params.module_ectx.counter_storage);
	if (counter_storage != NULL) {
		counter_storage_free(counter_storage);
	}
	counter_registry_fini(&config->cp_module.counter_registry);

	memory_bfree(
		&fuzz_params.mctx, config, sizeof(struct fwstate_module_config)
	);
	fuzz_params.cp_module = NULL;
}

static int32_t
fwstate_test_config(struct cp_module **cp_module) {
	struct fwstate_module_config *config =
		(struct fwstate_module_config *)memory_balloc(
			&fuzz_params.mctx, sizeof(struct fwstate_module_config)
		);

	if (!config) {
		return -ENOMEM;
	}

	// Initialize cp_module fields
	strtcpy(config->cp_module.name,
		"fwstate_test",
		sizeof(config->cp_module.name));
	memory_context_init_from(
		&config->cp_module.entity.memory_context,
		&fuzz_params.mctx,
		"fwstate_test"
	);

	config->cp_module.dp_module_idx = 0;
	config->cp_module.entity.agent = NULL;

	// The fwstate handler unconditionally resolves per-worker counter
	// addresses via counter_get_address(), so a valid counter_registry and
	// counter_storage must be provided or the handler dereferences NULL.
	// size=2 counters hold [packets, bytes]; size=1 counters hold
	// [packets].
	if (counter_registry_init(
		    &config->cp_module.counter_registry,
		    &config->cp_module.entity.memory_context
	    )) {
		goto error_config;
	}

	struct {
		const char *name;
		uint64_t size;
		uint64_t *dst;
	} counters[] = {
		{"fwstate_sync", 2, &config->sync_packets_counter_id},
		{"fwstate_passthrough", 2, &config->passthrough_counter_id},
		{"fwstate_sync_v4_inserted",
		 1,
		 &config->sync_v4_inserted_counter_id},
		{"fwstate_sync_v6_inserted",
		 1,
		 &config->sync_v6_inserted_counter_id},
		{"fwstate_sync_v4_insert_failed",
		 1,
		 &config->sync_v4_insert_failed_counter_id},
		{"fwstate_sync_v6_insert_failed",
		 1,
		 &config->sync_v6_insert_failed_counter_id},
		{"fwstate_sync_v4_suppressed",
		 1,
		 &config->sync_v4_suppressed_counter_id},
		{"fwstate_sync_v6_suppressed",
		 1,
		 &config->sync_v6_suppressed_counter_id},
		{"fwstate_external_dropped",
		 2,
		 &config->external_dropped_counter_id},
		{"fwstate_internal_forwarded",
		 2,
		 &config->internal_forwarded_counter_id},
		{"fwstate_sync_alloc_failed",
		 1,
		 &config->sync_alloc_failed_counter_id},
	};

	for (size_t i = 0; i < sizeof(counters) / sizeof(counters[0]); ++i) {
		uint64_t id = counter_registry_register(
			&config->cp_module.counter_registry,
			counters[i].name,
			counters[i].size,
			NULL
		);
		if (id == (uint64_t)-1) {
			goto error_registry;
		}
		*counters[i].dst = id;
	}

	if (counter_registry_link(
		    &config->cp_module.counter_registry, NULL, NULL
	    )) {
		goto error_registry;
	}

	struct counter_storage *cs = counter_storage_spawn(
		&fuzz_params.mctx, NULL, &config->cp_module.counter_registry
	);
	if (cs == NULL) {
		goto error_registry;
	}
	SET_OFFSET_OF(&fuzz_params.module_ectx.counter_storage, cs);
	fuzz_params.module_ectx.abs_counter_storage = cs;

	enum { map_slots = 1024, map_extra = 64 };
	static struct {
		fwmap_bucket_t
			buckets[map_slots / FWMAP_BUCKET_ENTRIES + map_extra];
		struct fw4_state_key keys[map_slots];
		struct fw_state_value values[map_slots];
	} v4;
	static struct {
		fwmap_bucket_t
			buckets[map_slots / FWMAP_BUCKET_ENTRIES + map_extra];
		struct fw6_state_key keys[map_slots];
		struct fw_state_value values[map_slots];
	} v6;
	static union fwmap_test_header v4_header, v6_header;
	v4_header.layer = fwmap_test_defaults;
	v4_header.layer.index_size = map_slots;
	v4_header.layer.extra_size = map_extra;
	v4_header.layer.key_size = sizeof(v4.keys[0]);
	v4_header.layer.value_size = sizeof(v4.values[0]);
	fwmap_test_bind(&v4_header.layer, v4.buckets, v4.keys, v4.values);
	v4_header.layer.key_equal_fn_id = FWMAP_KEY_EQUAL_FW4;
	v4_header.layer.copy_key_fn_id = FWMAP_COPY_KEY_FW4;
	v4_header.layer.update_value_fn_id = FWMAP_UPDATE_VALUE_FWSTATE;
	v4_header.layer.promote_value_fn_id = FWMAP_PROMOTE_VALUE_FWSTATE;
	v6_header.layer = fwmap_test_defaults;
	v6_header.layer.index_size = map_slots;
	v6_header.layer.extra_size = map_extra;
	v6_header.layer.key_size = sizeof(v6.keys[0]);
	v6_header.layer.value_size = sizeof(v6.values[0]);
	fwmap_test_bind(&v6_header.layer, v6.buckets, v6.keys, v6.values);
	v6_header.layer.key_equal_fn_id = FWMAP_KEY_EQUAL_FW6;
	v6_header.layer.copy_key_fn_id = FWMAP_COPY_KEY_FW6;
	v6_header.layer.update_value_fn_id = FWMAP_UPDATE_VALUE_FWSTATE;
	v6_header.layer.promote_value_fn_id = FWMAP_PROMOTE_VALUE_FWSTATE;
	static fwmap_t *v4_layers[] = {&v4_header.layer, NULL};
	static fwmap_t *v6_layers[] = {&v6_header.layer, NULL};
	static struct fwstate_map_prepared v4_prepared = {
		.tables[0] =
			{.layers = v4_layers,
			 .generation = &fuzz_map_v4.generation},
	};
	static struct fwstate_map_prepared v6_prepared = {
		.tables[0] =
			{.layers = v6_layers,
			 .generation = &fuzz_map_v6.generation},
	};

	// Wire the config's link indices to the stand-in objects through the
	// execution context: slot 0 names the v4 map, slot 1 the v6 map.
	// Both the relative and the absolute hops are set, the way a
	// published context carries them.
	memset(fuzz_object_ectxs, 0, sizeof(fuzz_object_ectxs));
	memset(fuzz_object_links, 0, sizeof(fuzz_object_links));
	fuzz_object_ectxs[0].abs_object_prepared = &v4_prepared;
	fuzz_object_ectxs[1].abs_object_prepared = &v6_prepared;
	SET_OFFSET_OF(&fuzz_object_ectxs[0].cp_object, &fuzz_map_v4.cp_object);
	fuzz_object_ectxs[0].abs_cp_object = &fuzz_map_v4.cp_object;
	SET_OFFSET_OF(&fuzz_object_ectxs[1].cp_object, &fuzz_map_v6.cp_object);
	fuzz_object_ectxs[1].abs_cp_object = &fuzz_map_v6.cp_object;
	SET_OFFSET_OF(&fuzz_object_links[0].object_ectx, &fuzz_object_ectxs[0]);
	fuzz_object_links[0].abs_object_ectx = &fuzz_object_ectxs[0];
	SET_OFFSET_OF(&fuzz_object_links[1].object_ectx, &fuzz_object_ectxs[1]);
	fuzz_object_links[1].abs_object_ectx = &fuzz_object_ectxs[1];
	fuzz_params.module_ectx.object_link_count = 2;
	SET_OFFSET_OF(
		&fuzz_params.module_ectx.object_links, &fuzz_object_links[0]
	);
	fuzz_params.module_ectx.abs_object_links = &fuzz_object_links[0];

	config->v4_object_link_idx = 0;
	config->v6_object_link_idx = 1;

	fwstate_fuzz_stash_init(
		&fuzz_map_v4.stash, &fuzz_slot_v4, &fuzz_records_v4[0]
	);
	fwstate_fuzz_stash_init(
		&fuzz_map_v6.stash, &fuzz_slot_v6, &fuzz_records_v6[0]
	);

	// One worker: its read position is the config's only one.
	memset(fuzz_positions, 0, sizeof(fuzz_positions));
	config->worker_count = 1;
	SET_OFFSET_OF(&config->positions, &fuzz_positions[0]);

	// Place the context as worker 0's in a stand-in generation and let the
	// module's commit handler link its prepared buffer.
	memset(&fuzz_prepared, 0, sizeof(fuzz_prepared));
	SET_OFFSET_OF(&fuzz_params.module_ectx.module_prepared, &fuzz_prepared);
	fuzz_params.module_ectx.abs_module_prepared = &fuzz_prepared;
	memset(&fuzz_gen, 0, sizeof(fuzz_gen));
	memset(&fuzz_gen_ectx, 0, sizeof(fuzz_gen_ectx));
	SET_OFFSET_OF(&fuzz_gen_ectx.cp_config_gen, &fuzz_gen);
	SET_OFFSET_OF(&fuzz_gen_ectx_ptr, &fuzz_gen_ectx);
	SET_OFFSET_OF(&fuzz_gen.config_gen_ectxs, &fuzz_gen_ectx_ptr);
	fuzz_gen.config_gen_ectx_count = 1;
	fuzz_params.module_ectx.abs_config_gen_ectx = &fuzz_gen_ectx;
	int32_t rc = fuzz_params.module->commit_ectx_handler(
		&fuzz_params.module_ectx, &config->cp_module
	);
	if (rc != 0) {
		return rc;
	}

	// Configure sync settings: one multicast emission endpoint and one
	// listener on the same address, so the wrapper packets are received
	// and the stash consumer emits.
	uint8_t src_addr[16] = {
		0xfd, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1
	};
	uint8_t multicast_addr[16] = {
		0xff, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01
	};
	struct fwstate_sync_endpoint *endpoint =
		(struct fwstate_sync_endpoint *)memory_balloc(
			&fuzz_params.mctx, sizeof(struct fwstate_sync_endpoint)
		);
	struct fwstate_sync_listen_endpoint *listener =
		(struct fwstate_sync_listen_endpoint *)memory_balloc(
			&fuzz_params.mctx,
			sizeof(struct fwstate_sync_listen_endpoint)
		);
	if (endpoint == NULL || listener == NULL) {
		if (endpoint != NULL) {
			memory_bfree(
				&fuzz_params.mctx,
				endpoint,
				sizeof(struct fwstate_sync_endpoint)
			);
		}
		if (listener != NULL) {
			memory_bfree(
				&fuzz_params.mctx,
				listener,
				sizeof(struct fwstate_sync_listen_endpoint)
			);
		}
		return -ENOMEM;
	}
	memcpy(endpoint->src_addr, src_addr, 16);
	memcpy(endpoint->dst_addr, multicast_addr, 16);
	endpoint->port = rte_cpu_to_be_16(9999);
	SET_OFFSET_OF(&config->sync_config.endpoints, endpoint);
	config->sync_config.endpoint_count = 1;
	memcpy(listener->dst_addr, multicast_addr, 16);
	listener->port = rte_cpu_to_be_16(9999);
	SET_OFFSET_OF(&config->sync_config.listeners, listener);
	config->sync_config.listener_count = 1;

	// Set timeouts
	config->sync_config.timeouts.tcp_syn_ack = 120000000000ULL;
	config->sync_config.timeouts.tcp_syn = 120000000000ULL;
	config->sync_config.timeouts.tcp_fin = 120000000000ULL;
	config->sync_config.timeouts.tcp = 120000000000ULL;
	config->sync_config.timeouts.udp = 30000000000ULL;
	config->sync_config.timeouts.default_ = 16000000000ULL;

	// Exercise the suppression path under fuzzing: a fixed window means
	// repeated frames for the same 5-tuple probe the fwmap without a write
	// lock and may be discarded, covering the new code path.
	config->sync_config.sync_suppress_timeout = 8000000000ULL;

	*cp_module = (struct cp_module *)config;
	return 0;

error_registry:
	counter_registry_fini(&config->cp_module.counter_registry);

error_config:
	memory_bfree(
		&fuzz_params.mctx, config, sizeof(struct fwstate_module_config)
	);
	return -ENOMEM;
}

static int32_t
fuzz_setup() {
	if (fuzzing_params_init(
		    &fuzz_params, "fwstate fuzzing", new_module_fwstate
	    ) != 0) {
		return EXIT_FAILURE;
	}

	// Create a minimal dp_worker structure for fwstate
	fuzz_params.worker =
		memory_balloc(&fuzz_params.mctx, sizeof(struct dp_worker));
	if (fuzz_params.worker == NULL) {
		return -ENOMEM;
	}
	memset(fuzz_params.worker, 0, sizeof(struct dp_worker));
	fuzz_params.worker->idx = 0;
	fuzz_params.worker->iterations = &fuzz_iterations;
	fuzz_params.worker->rx_mempool = fuzz_params.mempool;

	// Initialize TSC frequency (DPDK internal, needed for rte_get_tsc_hz())
	set_tsc_freq();

	// Initialize TSC clock for fwstate (needed for timeouts)
	if (tsc_clock_init(&fuzz_params.worker->clock) != 0) {
		return -ENOMEM;
	}

	if (fwstate_test_config(&fuzz_params.cp_module)) {
		return -ENOMEM;
	}

	// The exit-time cleanup frees the arena allocations above; register it
	// only after they all exist.
	atexit(fwstate_fuzz_cleanup);

	return 0;
}

// Helper to build a valid sync packet wrapper around fuzzer input
static void
build_sync_packet(
	uint8_t *pkt_data, const uint8_t *sync_payload, size_t payload_len
) {
	// Ethernet header with multicast destination
	struct rte_ether_hdr *eth = (struct rte_ether_hdr *)pkt_data;
	eth->dst_addr.addr_bytes[0] = 0x01; // Multicast
	eth->dst_addr.addr_bytes[1] = 0x00;
	eth->dst_addr.addr_bytes[2] = 0x5e;
	eth->dst_addr.addr_bytes[3] = 0x00;
	eth->dst_addr.addr_bytes[4] = 0x00;
	eth->dst_addr.addr_bytes[5] = 0x01;
	memset(eth->src_addr.addr_bytes, 0, 6);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_VLAN);

	// VLAN header
	struct rte_vlan_hdr *vlan = (struct rte_vlan_hdr *)(eth + 1);
	vlan->vlan_tci = 0;
	vlan->eth_proto = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	// IPv6 header
	struct rte_ipv6_hdr *ipv6 = (struct rte_ipv6_hdr *)(vlan + 1);
	ipv6->vtc_flow =
		rte_cpu_to_be_32(0x60000000); // IPv6, no traffic class/flow
	ipv6->payload_len =
		rte_cpu_to_be_16(sizeof(struct rte_udp_hdr) + payload_len);
	ipv6->proto = IPPROTO_UDP;
	ipv6->hop_limits = 64;

	// Source: all zeros for internal, or use fuzzer data for external
	memset(ipv6->src_addr.a, 0, 16);

	// Destination: ff02::1 (multicast)
	memset(ipv6->dst_addr.a, 0, 16);
	ipv6->dst_addr.a[0] = 0xff;
	ipv6->dst_addr.a[1] = 0x02;
	ipv6->dst_addr.a[15] = 0x01;

	// UDP header
	struct rte_udp_hdr *udp = (struct rte_udp_hdr *)(ipv6 + 1);
	udp->src_port = rte_cpu_to_be_16(12345);
	udp->dst_port = rte_cpu_to_be_16(9999); // Configured multicast port
	udp->dgram_len =
		rte_cpu_to_be_16(sizeof(struct rte_udp_hdr) + payload_len);
	udp->dgram_cksum = 0;

	// Copy sync frame payload
	memcpy(udp + 1, sync_payload, payload_len);

	// Calculate UDP checksum
	udp->dgram_cksum = rte_ipv6_udptcp_cksum(ipv6, udp);
}

int
LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) { // NOLINT
	if (fuzz_params.module == NULL) {
		if (fuzz_setup() != 0) {
			exit(1); // Proper setup is essential for continuing
		}
	}

	if (size > (MBUF_MAX_SIZE - RTE_PKTMBUF_HEADROOM)) {
		return 0;
	}

	// If input size is a multiple of sync frame size (56 bytes),
	// wrap it as a valid sync packet to test sync processing paths
	if (size > 0 && size % sizeof(struct fw_state_sync_frame) == 0 &&
	    size <= 512) { // Reasonable limit for sync frames
		const size_t hdr_size = sizeof(struct rte_ether_hdr) +
					sizeof(struct rte_vlan_hdr) +
					sizeof(struct rte_ipv6_hdr) +
					sizeof(struct rte_udp_hdr);

		// Each input is one round. Its frames are also stashed as
		// local events into the family map their address type names,
		// so the stash consumer and batched emission run on them.
		fuzz_iterations += 1;
		for (size_t off = 0; off < size;
		     off += sizeof(struct fw_state_sync_frame)) {
			const struct fw_state_sync_frame *frame =
				(const struct fw_state_sync_frame *)(data + off
				);
			struct fwstate_stash *stash =
				frame->addr_type == FW_STATE_ADDR_TYPE_IP6
					? &fuzz_map_v6.stash
					: &fuzz_map_v4.stash;
			struct fwstate_stash_slot *slot =
				ADDR_OF(&stash->slots);
			fwstate_stash_slot_sync_round(slot, fuzz_iterations);
			struct fwstate_sync_record *record =
				fwstate_stash_slot_next(
					slot,
					fwstate_stash_slot_records(slot),
					fwstate_stash_capacity(stash->size)
				);
			if (record == NULL) {
				break;
			}
			memcpy(&record->frame, frame, sizeof(record->frame));
			record->status = FWSTATE_SYNC_RECORD_PENDING;
			fwstate_stash_slot_commit(slot);
		}

		uint8_t packet_buffer[MBUF_MAX_SIZE];
		build_sync_packet(packet_buffer, data, size);

		return fuzzing_process_packet(
			&fuzz_params, packet_buffer, hdr_size + size
		);
	} else {
		// Use raw fuzzer input for other packet types
		fuzz_iterations += 1;
		return fuzzing_process_packet(&fuzz_params, data, size);
	}
}
