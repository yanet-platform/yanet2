/*
 * End-to-end test of the stateful NAT64 module: a nat64s stage fed by a
 * plain device pipeline, backed by real nat64state map objects.
 *
 * The outbound round creates the session (the packet leaves as IPv4 with
 * the pool's source address), the return round finds it through the wan
 * table (leaves as IPv6 towards the client), an unknown tuple is dropped,
 * and the session expires with the configured TTL.
 */

#include "api/agent.h"
#include "common/memory_address.h"
#include "common/memory_block.h"
#include "common/test_assert.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/icmp.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/dataplane_ut/mempool.h"
#include "lib/logging/log.h"
#include "lib/statemap/fwtable.h"

#include <errno.h>
#include <pthread.h>
#include <semaphore.h>
#include <string.h>
#include <unistd.h>

#include <netinet/ip_icmp.h>
#include <rte_ether.h>
#include <rte_icmp.h>
#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_tcp.h>
#include <rte_udp.h>

#include "common/strutils.h"
#include "devices/plain/api/controlplane.h"
#include "lib/controlplane/agent/agent.h"
#include "modules/nat64s/api/controlplane.h"
#include "modules/nat64s/dataplane/config.h"
#include "objects/fwstate/api/fwstate_map_nat64_object.h"

// The NAT64 prefixes the config carries: two network-specific
// documentation prefixes — a session uses the one its destination embeds
// under.
//
// The suite's remotes are documentation addresses, which only a
// network-specific prefix may stand for: the Well-Known Prefix is
// reserved for global ones (RFC 6052 3.1) and has its own scenario.
static const uint8_t nat64_prefix[12] = {
	0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0x01
};
static const uint8_t prefixes[2][12] = {
	{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0x01},
	{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0x64},
};
// The Well-Known Prefix, 64:ff9b::/96, in place of the suite's first one.
static const uint8_t well_known_prefixes[2][12] = {
	{0x00, 0x64, 0xff, 0x9b, 0, 0, 0, 0, 0, 0, 0, 0},
	{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0x64},
};
// A multicast prefix, ff0e::/96, in place of the suite's first one: the
// configuration is refused it at validation, and the dataplane refuses a
// multicast destination under any prefix, this one included.
static const uint8_t multicast_prefixes[2][12] = {
	{0xff, 0x0e, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
	{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0x64},
};
// Pool: 198.51.100.1 (TEST-NET-2).
static const uint32_t pool_addrs[1] = {RTE_BE32(RTE_IPV4(198, 51, 100, 1))};
// Client 2001:db8::1 and remote 192.0.2.34 (TEST-NET-1).
static const uint8_t client_addr[16] = {
	0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01
};
static const uint32_t remote_addr = RTE_BE32(RTE_IPV4(192, 0, 2, 34));
// Another address of the pool, one no session is ever translated to.
static const uint32_t other_pool_addr = RTE_BE32(RTE_IPV4(198, 51, 100, 9));
// A pool of that other address alone.
static const uint32_t other_pool[1] = {other_pool_addr};
// Both addresses of the suite's pools, the greater one first: the module
// is given the pool as it is, and sorts it itself.
static const uint32_t both_pools[2] = {other_pool_addr, pool_addrs[0]};
// The suite's address and one numerically greater whose last octet is the
// smaller: the two orders part here, and only the one the shared memory
// holds is the module's.
static const uint32_t wider_pool[2] = {
	RTE_BE32(RTE_IPV4(198, 51, 101, 0)),
	pool_addrs[0],
};
// The same remote as bytes, for the parameterized SYN builder.
static const uint8_t remote4[4] = {192, 0, 2, 34};
#define CLIENT_PORT 50000
#define REMOTE_PORT 443

// A whole harness round wired to the nat64s module: one agent with a
// session map, a nat64s config linked to it, and a plain device pipeline
// of the nat64s stage alone. The module's handler runs on its published
// context, with the pipeline left out: an input entry drops what its
// chain leaves behind, and no module stands behind this one to route a
// packet out.
struct nat64s_env {
	// The port the outbound session was translated to; written by the
	// outbound test, read by the return tests.
	uint16_t allocated_port;
	struct dataplane_ut *ut;
	struct agent *agent;
	struct fwstate_map_nat64_object *map;
	struct nat64s_module_config *config;
};

// The quoted packet lengths the zero-MTU scenario sends, each with the
// IPv6 MTU it must yield: the greatest plateau value below the length.
//
// A length one byte either side of a plateau value pins which side of it
// each value lies on.
static const struct {
	uint16_t total_length;
	uint32_t ipv6_mtu;
} quoted_lengths[] = {
	{1500, 1492},
	{1492, 1280},
	{1493, 1492},
	{2002, 1492},
	{2003, 2002},
	{8167, 8166},
	{1400, 1280},
};

// The session knobs one harness round is configured with.
struct nat64s_env_settings {
	uint32_t port_lo;
	uint32_t port_hi;
	struct nat64state_timeouts timeouts;
	// The MTU limits of the round; zero leaves each default.
	uint32_t mtu_ipv4;
	uint32_t mtu_ipv6;
	// Whether the config carries the Well-Known Prefix in place of the
	// suite's first one.
	bool well_known;
	// Whether the config carries the multicast prefix in place of the
	// suite's first one.
	bool multicast_prefix;
	// Whether the config carries the suite's second prefix alone.
	bool second_prefix_only;
	// The pool of the round; NULL leaves the suite's single address.
	const uint32_t *pool;
	uint64_t pool_count;
};

// The suite's timeouts, in seconds: alike for every lifetime, so that a
// scenario shaping its own writes the config. The request boundary would
// refuse two of them, the minimums of their lifetimes lying above.
#define NAT64S_TEST_TIMEOUTS                                                   \
	{.udp_timeout = 300,                                                   \
	 .icmp_timeout = 300,                                                  \
	 .tcp_transitory = 300,                                                \
	 .tcp_established = 300}

// The suite's own settings. The client's port (50000) falls outside the
// window, so its session is rewritten into it.
static const struct nat64s_env_settings nat64s_suite_settings = {
	.port_lo = 1024,
	.port_hi = 4096,
	.timeouts = NAT64S_TEST_TIMEOUTS,
};

// The module update carrying one settings block over the suite's map link.
static struct nat64s_module_update
nat64s_env_update(const struct nat64s_env_settings *settings) {
	const uint8_t *first = prefixes[0];
	if (settings->well_known) {
		first = well_known_prefixes[0];
	} else if (settings->multicast_prefix) {
		first = multicast_prefixes[0];
	}
	return (struct nat64s_module_update){
		.prefixes = settings->second_prefix_only ? prefixes[1] : first,
		.prefix_count = settings->second_prefix_only ? 1 : 2,
		.pool = settings->pool != NULL ? settings->pool : pool_addrs,
		.pool_count = settings->pool != NULL ? settings->pool_count : 1,
		.port_lo = settings->port_lo,
		.port_hi = settings->port_hi,
		.timeouts = settings->timeouts,
		.mtu_ipv4 = (uint16_t)settings->mtu_ipv4,
		.mtu_ipv6 = (uint16_t)settings->mtu_ipv6,
		.map_name = "sessions",
	};
}
// The suite's module as worker 0's published context holds it: the block
// its counters were resolved into when that context was built.
static struct nat64s_prepared *
nat64s_test_prepared(struct nat64s_env *env) {
	struct config_gen_ectx *generation = (struct config_gen_ectx *)
		dataplane_ut_published_ectx(env->ut, 0);
	if (generation == NULL) {
		return NULL;
	}
	struct device_ectx *device = config_gen_ectx_get_device(generation, 0);
	if (device == NULL || device->abs_input_pipelines == NULL) {
		return NULL;
	}
	struct device_entry_ectx *entry = device->abs_input_pipelines;
	for (size_t p = 0; p < entry->pipeline_count; ++p) {
		const struct pipeline_ectx *pipeline = entry->abs_pipelines[p];
		for (size_t f = 0; f < pipeline->length; ++f) {
			const struct function_ectx *function =
				pipeline->functions[f];
			for (size_t c = 0; c < function->chain_count; ++c) {
				const struct chain_ectx *chain =
					function->abs_chains[c];
				for (size_t m = 0; m < chain->length; ++m) {
					const struct module_ectx *module =
						chain->modules[m];
					if (module->abs_cp_module ==
					    &env->config->cp_module) {
						return module
							->abs_module_prepared;
					}
				}
			}
		}
	}
	return NULL;
}

// One counter of the suite's module, as worker 0 counted it.
//
// The worker counts in its own storage, so a scenario reads the counter
// through the worker's block; a module the worker's context does not carry
// reads as zero, which the scenario's own expectation then catches.
static uint64_t
nat64s_stat(struct nat64s_env *env, enum nat64s_stat stat) {
	struct nat64s_prepared *prepared = nat64s_test_prepared(env);
	if (prepared == NULL || prepared->stats[stat] == NULL) {
		return 0;
	}
	return *prepared->stats[stat];
}

static int
nat64s_env_init(
	struct nat64s_env *env, const struct nat64s_env_settings *settings
) {
	memset(env, 0, sizeof(*env));

	const char *port_names[] = {"dev0"};
	const char *module_names[] = {"nat64s"};
	const char *devs_to_load[] = {"plain"};
	const char *objs_to_load[] = {FWSTATE_MAP_NAT64_OBJECT_TYPE};
	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 25,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices = port_names,
		.device_count = 1,
		.modules = module_names,
		.module_count = 1,
		.devices_to_load = devs_to_load,
		.devices_to_load_count = 1,
		.objects_to_load = objs_to_load,
		.objects_to_load_count = 1,
	};
	env->ut = dataplane_ut_new(&cfg);
	TEST_ASSERT_NOT_NULL(env->ut, "dataplane_ut_new returned NULL");

	struct yanet_shm *shm = dataplane_ut_shm(env->ut);
	yanet_error *err = NULL;
	env->agent = agent_attach(shm, 0, "nat64s-test", 8u << 20, &err);
	TEST_ASSERT_NOT_NULL(
		env->agent,
		"agent_attach failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	// Session tables: small but real, both sides of one object.
	env->map = (struct fwstate_map_nat64_object *)
		fwstate_map_nat64_object_config_new(
			env->agent, "sessions", &err
		);
	TEST_ASSERT_NOT_NULL(env->map, "nat64state map create failed");
	struct fwstate_map_create_config create = {
		.index_size = 1024,
		.extra_bucket_count = 64,
		.worker_count = 1,
	};
	TEST_ASSERT_SUCCESS(
		fwstate_map_nat64_object_create(env->map, &create),
		"nat64state map init failed"
	);

	struct cp_object *objects[] = {&env->map->cp_object};
	TEST_ASSERT_SUCCESS(
		agent_update_objects(env->agent, 1, objects, &err),
		"agent_update_objects failed"
	);

	// The module: prefixes, pool, the map link, and the settings' window
	// and timeouts.
	struct cp_module *module =
		nat64s_module_config_create(env->agent, "t0", &err);
	TEST_ASSERT_NOT_NULL(module, "nat64s_module_config_create failed");
	env->config = (struct nat64s_module_config *)container_of(
		module, struct nat64s_module_config, cp_module
	);

	struct nat64s_module_update update = nat64s_env_update(settings);
	TEST_ASSERT_SUCCESS(
		nat64s_module_config_update(module, &update, &err),
		"nat64s_module_config_update failed"
	);

	struct cp_module *modules[] = {module};
	TEST_ASSERT_SUCCESS(
		agent_update_modules(env->agent, 1, modules, &err),
		"module update failed"
	);

	const char *chain_types[] = {"nat64s"};
	const char *chain_names[] = {"t0"};
	struct cp_chain_config *chain =
		cp_chain_config_create("chain", 1, chain_types, chain_names);
	TEST_ASSERT_NOT_NULL(chain, "cp_chain_config_create failed");
	struct cp_function_config *function =
		cp_function_config_create("function", 1);
	TEST_ASSERT_NOT_NULL(function, "cp_function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(function, 0, chain, 1),
		"cp_function_config_set_chain failed"
	);
	struct cp_function_config *functions[] = {function};
	TEST_ASSERT_SUCCESS(
		agent_update_functions(env->agent, 1, functions, &err),
		"function update failed"
	);
	cp_function_config_free(function);

	struct cp_pipeline_config *input_pipeline =
		cp_pipeline_config_create("input", 1);
	TEST_ASSERT_NOT_NULL(input_pipeline, "input pipeline alloc failed");
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(input_pipeline, 0, "function"),
		"input pipeline setup failed"
	);
	struct cp_pipeline_config *output_pipeline =
		cp_pipeline_config_create("output", 0);
	TEST_ASSERT_NOT_NULL(output_pipeline, "output pipeline alloc failed");
	struct cp_pipeline_config *pipelines[] = {
		input_pipeline, output_pipeline
	};
	TEST_ASSERT_SUCCESS(
		agent_update_pipelines(env->agent, 2, pipelines, &err),
		"pipeline update failed"
	);
	cp_pipeline_config_free(input_pipeline);
	cp_pipeline_config_free(output_pipeline);

	struct cp_device_plain_config *device_config =
		cp_device_plain_config_new("dev0", 1, 1, &err);
	TEST_ASSERT_NOT_NULL(
		device_config, "cp_device_plain_config_new failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_device_plain_config_set_input_pipeline(
			device_config, 0, "input", 1
		),
		"input device pipeline setup failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_device_plain_config_set_output_pipeline(
			device_config, 0, "output", 1
		),
		"output device pipeline setup failed"
	);
	struct cp_device *device =
		cp_device_plain_new(env->agent, device_config, &err);
	cp_device_plain_config_free(device_config);
	TEST_ASSERT_NOT_NULL(device, "cp_device_plain_new failed");
	struct cp_device *devices[] = {device};
	TEST_ASSERT_SUCCESS(
		agent_update_devices(env->agent, 1, devices, &err),
		"device update failed"
	);
	yanet_error *device_err = NULL;
	cp_device_plain_free(device, &device_err);
	yanet_error_free(device_err);

	return TEST_SUCCESS;
}

static void
nat64s_env_fini(struct nat64s_env *env) {
	agent_detach(env->agent);
	dataplane_ut_free(env->ut);
}

// Reconfigure the suite's live module in place through the module's API
// with the settings' window and timeouts.
//
// Only the single-threaded harness allows a published config to change
// underneath the dataplane: an operator's update publishes a fresh one.
static int
nat64s_env_reconfigure(
	struct nat64s_env *env, const struct nat64s_env_settings *settings
) {
	struct nat64s_module_update update = nat64s_env_update(settings);
	yanet_error *err = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_module_config_update(
			&env->config->cp_module, &update, &err
		),
		"nat64s_module_config_update failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	yanet_error_free(err);
	return TEST_SUCCESS;
}

// Build a parsed IPv6 TCP SYN from the given client to the remote under
// the NAT64 prefix.
static int
nat64s_make_v6_syn_from(
	struct nat64s_env *env,
	const uint8_t client6[16],
	uint16_t client_port,
	const uint8_t remote[4],
	struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");

	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv6_hdr) +
			sizeof(struct rte_tcp_hdr)
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ipv6 = (struct rte_ipv6_hdr *)(ether + 1);
	memcpy(ipv6->src_addr, client6, 16);
	memcpy(ipv6->dst_addr, nat64_prefix, 12);
	memcpy(&ipv6->dst_addr[12], remote, 4);
	ipv6->proto = IPPROTO_TCP;
	ipv6->payload_len = rte_cpu_to_be_16(sizeof(struct rte_tcp_hdr));

	struct rte_tcp_hdr *tcp = (struct rte_tcp_hdr *)(ipv6 + 1);
	tcp->src_port = rte_cpu_to_be_16(client_port);
	tcp->dst_port = rte_cpu_to_be_16(REMOTE_PORT);
	tcp->tcp_flags = RTE_TCP_SYN_FLAG;
	tcp->data_off = (sizeof(struct rte_tcp_hdr) / 4) << 4;

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

static int
nat64s_make_v6_syn_to(
	struct nat64s_env *env,
	uint16_t client_port,
	const uint8_t remote[4],
	struct packet **out
) {
	return nat64s_make_v6_syn_from(
		env, client_addr, client_port, remote, out
	);
}

static int
nat64s_make_v6_syn(
	struct nat64s_env *env, uint16_t client_port, struct packet **out
) {
	return nat64s_make_v6_syn_to(env, client_port, remote4, out);
}

// A SYN to the test remote embedded under the config's second prefix.
static int
nat64s_make_v6_syn_to2(
	struct nat64s_env *env, uint16_t client_port, struct packet **out
) {
	struct packet *packet = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to(env, client_port, remote4, &packet),
		"build failed"
	);
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);
	memcpy(ipv6->dst_addr, prefixes[1], 12);
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed TCP SYN from the client to the remote under the NAT64
// prefix, with a Routing header of the given type ahead of the TCP
// header.
static int
nat64s_make_v6_syn_with_routing(
	struct nat64s_env *env,
	uint16_t client_port,
	uint8_t routing_type,
	struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");

	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv6_hdr) + 8 +
			sizeof(struct rte_tcp_hdr)
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ipv6 = (struct rte_ipv6_hdr *)(ether + 1);
	memcpy(ipv6->src_addr, client_addr, 16);
	memcpy(ipv6->dst_addr, nat64_prefix, 12);
	memcpy(&ipv6->dst_addr[12], remote4, 4);
	ipv6->proto = IPPROTO_ROUTING;
	ipv6->payload_len = rte_cpu_to_be_16(8 + sizeof(struct rte_tcp_hdr));

	uint8_t *routing = (uint8_t *)(ipv6 + 1);
	routing[0] = IPPROTO_TCP; // next header
	routing[1] = 0;		  // eight bytes, less one unit
	routing[2] = routing_type;
	routing[3] = 0; // segments left

	struct rte_tcp_hdr *tcp = (struct rte_tcp_hdr *)(routing + 8);
	tcp->src_port = rte_cpu_to_be_16(client_port);
	tcp->dst_port = rte_cpu_to_be_16(REMOTE_PORT);
	tcp->tcp_flags = RTE_TCP_SYN_FLAG;
	tcp->data_off = (sizeof(struct rte_tcp_hdr) / 4) << 4;

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed IPv4 TCP packet from the remote towards the pool.
static int
nat64s_make_v4_reply(
	struct nat64s_env *env, uint16_t client_port, struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");

	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv4_hdr) +
			sizeof(struct rte_tcp_hdr)
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *ipv4 = (struct rte_ipv4_hdr *)(ether + 1);
	ipv4->version_ihl = RTE_IPV4_VHL_DEF;
	ipv4->total_length = rte_cpu_to_be_16(
		sizeof(struct rte_ipv4_hdr) + sizeof(struct rte_tcp_hdr)
	);
	ipv4->next_proto_id = IPPROTO_TCP;
	ipv4->src_addr = remote_addr;
	ipv4->dst_addr = pool_addrs[0];

	struct rte_tcp_hdr *tcp = (struct rte_tcp_hdr *)(ipv4 + 1);
	tcp->src_port = rte_cpu_to_be_16(REMOTE_PORT);
	tcp->dst_port = rte_cpu_to_be_16(client_port);
	tcp->tcp_flags = RTE_TCP_SYN_FLAG | RTE_TCP_ACK_FLAG;
	tcp->data_off = (sizeof(struct rte_tcp_hdr) / 4) << 4;

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed IPv6 TCP segment or UDP datagram from the given client
// to the remote under the NAT64 prefix, from and to the given ports.
static int
nat64s_make_v6_datagram(
	struct nat64s_env *env,
	const uint8_t client6[16],
	uint16_t sport,
	const uint8_t remote[4],
	uint16_t dport,
	bool tcp,
	struct packet **out
) {
	const uint16_t proto = tcp ? IPPROTO_TCP : IPPROTO_UDP;
	const size_t transport =
		tcp ? sizeof(struct rte_tcp_hdr) : sizeof(struct rte_udp_hdr);
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");

	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv6_hdr) +
			transport
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ipv6 = (struct rte_ipv6_hdr *)(ether + 1);
	memcpy(ipv6->src_addr, client6, 16);
	memcpy(ipv6->dst_addr, nat64_prefix, 12);
	memcpy(&ipv6->dst_addr[12], remote, 4);
	ipv6->proto = proto;
	ipv6->payload_len = rte_cpu_to_be_16(transport);

	struct rte_tcp_hdr *segment = (struct rte_tcp_hdr *)(ipv6 + 1);
	struct rte_udp_hdr *datagram = (struct rte_udp_hdr *)(ipv6 + 1);
	if (tcp) {
		segment->src_port = rte_cpu_to_be_16(sport);
		segment->dst_port = rte_cpu_to_be_16(dport);
		segment->tcp_flags = RTE_TCP_SYN_FLAG;
		segment->data_off = (sizeof(struct rte_tcp_hdr) / 4) << 4;
	} else {
		datagram->src_port = rte_cpu_to_be_16(sport);
		datagram->dst_port = rte_cpu_to_be_16(dport);
		datagram->dgram_len =
			rte_cpu_to_be_16(sizeof(struct rte_udp_hdr));
	}

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed IPv6 UDP datagram from the client to the remote under
// the NAT64 prefix.
static int
nat64s_make_v6_udp(
	struct nat64s_env *env, uint16_t client_port, struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");

	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv6_hdr) +
			sizeof(struct rte_udp_hdr)
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ipv6 = (struct rte_ipv6_hdr *)(ether + 1);
	memcpy(ipv6->src_addr, client_addr, 16);
	memcpy(ipv6->dst_addr, nat64_prefix, 12);
	memcpy(&ipv6->dst_addr[12], remote4, 4);
	ipv6->proto = IPPROTO_UDP;
	ipv6->payload_len = rte_cpu_to_be_16(sizeof(struct rte_udp_hdr));

	struct rte_udp_hdr *udp = (struct rte_udp_hdr *)(ipv6 + 1);
	udp->src_port = rte_cpu_to_be_16(client_port);
	udp->dst_port = rte_cpu_to_be_16(REMOTE_PORT);
	udp->dgram_len = rte_cpu_to_be_16(sizeof(struct rte_udp_hdr));

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed IPv4 UDP datagram from the remote towards the pool.
static int
nat64s_make_v4_udp_reply(
	struct nat64s_env *env, uint16_t allocated_port, struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");

	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv4_hdr) +
			sizeof(struct rte_udp_hdr)
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *ipv4 = (struct rte_ipv4_hdr *)(ether + 1);
	ipv4->version_ihl = RTE_IPV4_VHL_DEF;
	ipv4->total_length = rte_cpu_to_be_16(
		sizeof(struct rte_ipv4_hdr) + sizeof(struct rte_udp_hdr)
	);
	ipv4->next_proto_id = IPPROTO_UDP;
	ipv4->src_addr = remote_addr;
	ipv4->dst_addr = pool_addrs[0];

	struct rte_udp_hdr *udp = (struct rte_udp_hdr *)(ipv4 + 1);
	udp->src_port = rte_cpu_to_be_16(REMOTE_PORT);
	udp->dst_port = rte_cpu_to_be_16(allocated_port);
	udp->dgram_len = rte_cpu_to_be_16(sizeof(struct rte_udp_hdr));

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed ICMPv6 echo request with the given identifier from the
// given client.
static int
nat64s_make_v6_echo_from(
	struct nat64s_env *env,
	const uint8_t client6[16],
	uint16_t ident,
	struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");
	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv6_hdr) + 8
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));
	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);
	struct rte_ipv6_hdr *ipv6 = (struct rte_ipv6_hdr *)(ether + 1);
	memcpy(ipv6->src_addr, client6, 16);
	memcpy(ipv6->dst_addr, nat64_prefix, 12);
	memcpy(&ipv6->dst_addr[12], remote4, 4);
	ipv6->proto = IPPROTO_ICMPV6;
	ipv6->payload_len = rte_cpu_to_be_16(8);
	uint8_t *icmp = (uint8_t *)(ipv6 + 1);
	icmp[0] = 128; // echo request
	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	// Identifier past parse so the checksum need not be valid.
	rte_be16_t *idp = (rte_be16_t *)(icmp + 4);
	*idp = rte_cpu_to_be_16(ident);
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed ICMPv6 echo request from the client.
static int
nat64s_make_v6_echo(
	struct nat64s_env *env, uint16_t ident, struct packet **out
) {
	return nat64s_make_v6_echo_from(env, client_addr, ident, out);
}

// Build a parsed IPv4 TCP reply from the remote towards the pool, its
// IPv4 header extended by four option bytes: a source-route option of
// the given type, or nothing but the end of the options list when the
// type is zero.
static int
nat64s_make_v4_reply_with_option(
	struct nat64s_env *env,
	uint16_t allocated_port,
	uint8_t option_type,
	struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");

	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + 24 + sizeof(struct rte_tcp_hdr)
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *ipv4 = (struct rte_ipv4_hdr *)(ether + 1);
	ipv4->version_ihl = RTE_IPV4_VHL_DEF + 1;
	ipv4->total_length = rte_cpu_to_be_16(24 + sizeof(struct rte_tcp_hdr));
	ipv4->next_proto_id = IPPROTO_TCP;
	ipv4->src_addr = remote_addr;
	ipv4->dst_addr = pool_addrs[0];

	uint8_t *options = (uint8_t *)(ipv4 + 1);
	options[0] = option_type;
	options[1] = option_type ? 4 : 0; // length
	options[2] = option_type ? 4 : 0; // pointer into the route data

	struct rte_tcp_hdr *tcp = (struct rte_tcp_hdr *)(options + 4);
	tcp->src_port = rte_cpu_to_be_16(REMOTE_PORT);
	tcp->dst_port = rte_cpu_to_be_16(allocated_port);
	tcp->tcp_flags = RTE_TCP_SYN_FLAG | RTE_TCP_ACK_FLAG;
	tcp->data_off = (sizeof(struct rte_tcp_hdr) / 4) << 4;

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed ICMPv4 echo reply from the remote towards the pool.
static int
nat64s_make_v4_echo_reply(
	struct nat64s_env *env, uint16_t ident, struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");
	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv4_hdr) + 8
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));
	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	struct rte_ipv4_hdr *ipv4 = (struct rte_ipv4_hdr *)(ether + 1);
	ipv4->version_ihl = RTE_IPV4_VHL_DEF;
	ipv4->total_length = rte_cpu_to_be_16(sizeof(struct rte_ipv4_hdr) + 8);
	ipv4->next_proto_id = IPPROTO_ICMP;
	ipv4->src_addr = remote_addr;
	ipv4->dst_addr = pool_addrs[0];
	uint8_t *icmp = (uint8_t *)(ipv4 + 1);
	icmp[0] = ICMP_ECHOREPLY;
	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	rte_be16_t *idp = (rte_be16_t *)(icmp + 4);
	*idp = rte_cpu_to_be_16(ident);
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed ICMPv4 Fragmentation Needed error from the remote,
// quoting the translated outbound packet of the session.
static int
nat64s_make_v4_frag_needed(
	struct nat64s_env *env, uint16_t allocated_port, struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");

	size_t icmp_len =
		8 + sizeof(struct rte_ipv4_hdr) + sizeof(struct rte_tcp_hdr);
	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv4_hdr) +
			icmp_len +
			// Tailroom for the embedded header growth of the
			// translation.
			sizeof(struct rte_ipv6_hdr)
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *ipv4 = (struct rte_ipv4_hdr *)(ether + 1);
	ipv4->version_ihl = RTE_IPV4_VHL_DEF;
	ipv4->total_length =
		rte_cpu_to_be_16(sizeof(struct rte_ipv4_hdr) + icmp_len);
	ipv4->next_proto_id = IPPROTO_ICMP;
	ipv4->src_addr = remote_addr;
	ipv4->dst_addr = pool_addrs[0];

	uint8_t *icmp = (uint8_t *)(ipv4 + 1);
	icmp[0] = ICMP_DEST_UNREACH; // type
	icmp[1] = ICMP_FRAG_NEEDED;  // code

	struct rte_ipv4_hdr *emb = (struct rte_ipv4_hdr *)(icmp + 8);
	emb->version_ihl = RTE_IPV4_VHL_DEF;
	emb->total_length = rte_cpu_to_be_16(
		sizeof(struct rte_ipv4_hdr) + sizeof(struct rte_tcp_hdr)
	);
	emb->next_proto_id = IPPROTO_TCP;
	emb->src_addr = pool_addrs[0];
	emb->dst_addr = remote_addr;

	struct rte_tcp_hdr *emb_tcp = (struct rte_tcp_hdr *)(emb + 1);
	emb_tcp->src_port = rte_cpu_to_be_16(allocated_port);
	emb_tcp->dst_port = rte_cpu_to_be_16(REMOTE_PORT);
	emb_tcp->data_off = (sizeof(struct rte_tcp_hdr) / 4) << 4;

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Build the remote's error of the suite's session with four bytes of
// options in the quoted IPv4 header, ahead of the quoted TCP header.
static int
nat64s_make_v4_frag_needed_with_ip_options(
	struct nat64s_env *env, uint16_t allocated_port, struct packet **out
) {
	struct packet *packet = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, allocated_port, &packet),
		"build failed"
	);
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	TEST_ASSERT_NOT_NULL(
		rte_pktmbuf_append(mbuf, 4), "packet payload allocation failed"
	);
	struct rte_ipv4_hdr *emb = rte_pktmbuf_mtod_offset(
		mbuf,
		struct rte_ipv4_hdr *,
		packet->transport_header.offset + sizeof(struct rte_icmp_hdr)
	);
	memmove((uint8_t *)emb + 24, emb + 1, sizeof(struct rte_tcp_hdr));
	// The options are an end-of-option-list byte, then padding.
	memset(emb + 1, 0, 4);
	emb->version_ihl = RTE_IPV4_VHL_DEF + 1;
	emb->total_length = rte_cpu_to_be_16(24 + sizeof(struct rte_tcp_hdr));
	struct rte_ipv4_hdr *outer = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, packet->network_header.offset
	);
	outer->total_length =
		rte_cpu_to_be_16(rte_be_to_cpu_16(outer->total_length) + 4);
	*out = packet;
	return TEST_SUCCESS;
}

// Build the remote's Fragmentation Needed error around a quoted packet
// of the given total length — its IPv4 and TCP headers, then zero payload
// — with no next-hop MTU in it, as a router implementing no RFC 1191
// sends the error.
static int
nat64s_make_v4_frag_needed_without_mtu(
	struct nat64s_env *env,
	uint16_t allocated_port,
	uint16_t total_length,
	struct packet **out
) {
	struct packet *packet = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, allocated_port, &packet),
		"build failed"
	);
	size_t headers =
		sizeof(struct rte_ipv4_hdr) + sizeof(struct rte_tcp_hdr);
	TEST_ASSERT(
		total_length >= headers, "the quote is shorter than its headers"
	);
	uint8_t *payload = (uint8_t *)rte_pktmbuf_append(
		packet_to_mbuf(packet), total_length - headers
	);
	TEST_ASSERT_NOT_NULL(payload, "packet payload allocation failed");
	memset(payload, 0, total_length - headers);

	struct rte_ipv4_hdr *outer = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(packet),
		struct rte_ipv4_hdr *,
		packet->network_header.offset
	);
	outer->total_length = rte_cpu_to_be_16(
		rte_be_to_cpu_16(outer->total_length) + total_length - headers
	);
	struct rte_ipv4_hdr *emb = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(packet),
		struct rte_ipv4_hdr *,
		packet->transport_header.offset + sizeof(struct rte_icmp_hdr)
	);
	emb->total_length = rte_cpu_to_be_16(total_length);
	struct yanet_icmp_hdr *icmp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(packet),
		struct yanet_icmp_hdr *,
		packet->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		icmp->yanet_icmp_nextmtu,
		(rte_be16_t)0,
		"the error must carry no next-hop MTU"
	);
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed ICMPv4 Destination Unreachable error from the remote,
// quoting the translated outbound echo request of an echo session.
static int
nat64s_make_v4_error_quoting_echo(
	struct nat64s_env *env, uint16_t translated_ident, struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");

	size_t icmp_len = 8 + sizeof(struct rte_ipv4_hdr) + 8;
	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv4_hdr) +
			icmp_len +
			// Tailroom for the embedded header growth of the
			// translation.
			sizeof(struct rte_ipv6_hdr)
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *ipv4 = (struct rte_ipv4_hdr *)(ether + 1);
	ipv4->version_ihl = RTE_IPV4_VHL_DEF;
	ipv4->total_length =
		rte_cpu_to_be_16(sizeof(struct rte_ipv4_hdr) + icmp_len);
	ipv4->next_proto_id = IPPROTO_ICMP;
	ipv4->src_addr = remote_addr;
	ipv4->dst_addr = pool_addrs[0];

	uint8_t *icmp = (uint8_t *)(ipv4 + 1);
	icmp[0] = ICMP_DEST_UNREACH;

	struct rte_ipv4_hdr *emb = (struct rte_ipv4_hdr *)(icmp + 8);
	emb->version_ihl = RTE_IPV4_VHL_DEF;
	emb->total_length = rte_cpu_to_be_16(sizeof(struct rte_ipv4_hdr) + 8);
	emb->next_proto_id = IPPROTO_ICMP;
	emb->src_addr = pool_addrs[0];
	emb->dst_addr = remote_addr;

	uint8_t *emb_icmp = (uint8_t *)(emb + 1);
	emb_icmp[0] = ICMP_ECHO;
	*(rte_be16_t *)(emb_icmp + 4) = rte_cpu_to_be_16(translated_ident);

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed ICMPv6 Packet Too Big error from the client, quoting the
// inbound packet of the session (remote -> client): the reversed
// orientation of the stored session.
static int
nat64s_make_v6_packet_too_big(
	struct nat64s_env *env, uint16_t client_port, struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");

	size_t icmp_len =
		8 + sizeof(struct rte_ipv6_hdr) + sizeof(struct rte_tcp_hdr);
	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv6_hdr) +
			icmp_len
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ipv6 = (struct rte_ipv6_hdr *)(ether + 1);
	memcpy(ipv6->src_addr, client_addr, 16);
	memcpy(ipv6->dst_addr, nat64_prefix, 12);
	memcpy(&ipv6->dst_addr[12], &remote_addr, sizeof(remote_addr));
	ipv6->proto = IPPROTO_ICMPV6;
	ipv6->payload_len = rte_cpu_to_be_16(icmp_len);

	uint8_t *icmp = (uint8_t *)(ipv6 + 1);
	icmp[0] = 2; // ICMP6_PACKET_TOO_BIG
	icmp[1] = 0;

	struct rte_ipv6_hdr *emb = (struct rte_ipv6_hdr *)(icmp + 8);
	memcpy(emb->src_addr, nat64_prefix, 12);
	memcpy(&emb->src_addr[12], &remote_addr, sizeof(remote_addr));
	memcpy(emb->dst_addr, client_addr, 16);
	emb->proto = IPPROTO_TCP;
	emb->payload_len = rte_cpu_to_be_16(sizeof(struct rte_tcp_hdr));

	struct rte_tcp_hdr *emb_tcp = (struct rte_tcp_hdr *)(emb + 1);
	emb_tcp->src_port = rte_cpu_to_be_16(REMOTE_PORT);
	emb_tcp->dst_port = rte_cpu_to_be_16(client_port);
	emb_tcp->data_off = (sizeof(struct rte_tcp_hdr) / 4) << 4;

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Build the client-side error of the suite's session with a Hop-by-Hop
// header ahead of the quoted TCP header, as the remote may have sent it.
static int
nat64s_make_v6_packet_too_big_with_options(
	struct nat64s_env *env, uint16_t client_port, struct packet **out
) {
	struct packet *packet = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big(env, client_port, &packet),
		"build failed"
	);
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	TEST_ASSERT_NOT_NULL(
		rte_pktmbuf_append(mbuf, 8), "packet payload allocation failed"
	);
	uint8_t *icmp = rte_pktmbuf_mtod_offset(
		mbuf, uint8_t *, packet->transport_header.offset
	);
	struct rte_ipv6_hdr *emb = (struct rte_ipv6_hdr *)(icmp + 8);
	uint8_t *options = (uint8_t *)(emb + 1);
	memmove(options + 8, options, sizeof(struct rte_tcp_hdr));
	options[0] = IPPROTO_TCP; // the header that follows
	options[1] = 0;		  // its length in eight-octet units, less one
	memset(options + 2, 0, 6);
	emb->proto = IPPROTO_HOPOPTS;
	emb->payload_len =
		rte_cpu_to_be_16(rte_be_to_cpu_16(emb->payload_len) + 8);

	struct rte_ipv6_hdr *outer = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);
	outer->payload_len =
		rte_cpu_to_be_16(rte_be_to_cpu_16(outer->payload_len) + 8);
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed ICMPv6 Packet Too Big error from the client, quoting the
// inbound echo reply of an echo session as the client received it, under
// its own identifier.
static int
nat64s_make_v6_packet_too_big_quoting_echo(
	struct nat64s_env *env, uint16_t ident, struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");
	size_t icmp_len = 8 + sizeof(struct rte_ipv6_hdr) + 8;
	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv6_hdr) +
			icmp_len
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));

	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);
	struct rte_ipv6_hdr *ipv6 = (struct rte_ipv6_hdr *)(ether + 1);
	memcpy(ipv6->src_addr, client_addr, 16);
	memcpy(ipv6->dst_addr, nat64_prefix, 12);
	memcpy(&ipv6->dst_addr[12], remote4, 4);
	ipv6->proto = IPPROTO_ICMPV6;
	ipv6->payload_len = rte_cpu_to_be_16(icmp_len);

	uint8_t *icmp = (uint8_t *)(ipv6 + 1);
	icmp[0] = 2; // ICMP6_PACKET_TOO_BIG

	struct rte_ipv6_hdr *emb = (struct rte_ipv6_hdr *)(icmp + 8);
	memcpy(emb->src_addr, nat64_prefix, 12);
	memcpy(&emb->src_addr[12], remote4, 4);
	memcpy(emb->dst_addr, client_addr, 16);
	emb->proto = IPPROTO_ICMPV6;
	emb->payload_len = rte_cpu_to_be_16(8);

	uint8_t *emb_icmp = (uint8_t *)(emb + 1);
	emb_icmp[0] = 129; // echo reply
	*(rte_be16_t *)(emb_icmp + 4) = rte_cpu_to_be_16(ident);

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// Run one packet through the module. On return *out holds the emitted
// packet and *dropped tells whether it was dropped instead; a dropped
// packet is freed here.
static int
nat64s_run(
	struct nat64s_env *env,
	struct packet *packet,
	struct packet **out,
	bool *dropped
) {
	struct packet_list input;
	packet_list_init(&input);
	packet_list_add(&input, packet);
	struct dataplane_ut_round_result result;
	TEST_ASSERT_SUCCESS(
		dataplane_ut_run_module(
			env->ut, 0, &env->config->cp_module, &input, &result
		),
		"the module must be published"
	);

	*out = packet_list_pop(&result.output);
	struct packet *drop = packet_list_pop(&result.drop);
	TEST_ASSERT_NULL(
		packet_list_pop(&result.output),
		"the round must emit at most one packet"
	);
	TEST_ASSERT(
		*out == NULL || drop == NULL,
		"a packet must not be both output and dropped"
	);
	*dropped = drop != NULL;
	if (drop != NULL) {
		rte_pktmbuf_free(packet_to_mbuf(drop));
	}
	return TEST_SUCCESS;
}

// A return packet the translation refuses refreshes nothing.
//
// The translation refuses a packet carrying a source-route option
// itself. Such a reply of a live session is dropped and does not keep
// the session alive: past its timeout without a translated packet, the
// session is gone. The same reply with no such option is translated.
static int
test_refused_return_packet_refreshes_nothing(struct nat64s_env *env) {
	const uint64_t sec = 1000000000ull;
	const uint64_t now = 3900000000000ull;
	dataplane_ut_set_time_ns(env->ut, now);
	// A port inside the window is the session's on both sides.
	const uint16_t port = 2120;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must open the session");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The control: a reply whose header ends its options list at once is
	// translated.
	dataplane_ut_set_time_ns(env->ut, now + 100 * sec);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply_with_option(env, port, 0, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped, "a reply without a source route must be translated"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The remote's reply with a source-route option is dropped, and is
	// no translation.
	dataplane_ut_set_time_ns(env->ut, now + 250 * sec);
	uint64_t translated = nat64s_stat(env, NAT64S_TRANSLATED_V4_TO_V6);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply_with_option(env, port, 0x83, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out, "a reply with a source-route option must not be forwarded"
	);
	TEST_ASSERT(
		dropped, "a reply with a source-route option must be dropped"
	);
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_TRANSLATED_V4_TO_V6),
		translated,
		"a refused packet is no translation"
	);

	// Past its timeout since the last translated packet, the session is
	// gone.
	dataplane_ut_set_time_ns(env->ut, now + 500 * sec);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	struct rte_tcp_hdr *ack = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct rte_tcp_hdr *,
		in->transport_header.offset
	);
	ack->tcp_flags = RTE_TCP_ACK_FLAG;
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out, "a refused return packet must not keep a session alive"
	);
	TEST_ASSERT(dropped, "the session must have aged out unrefreshed");
	return TEST_SUCCESS;
}

// Refresh the suite's own session at the current time, so that an error
// about it is not dropped as one about an expired flow.
static int
nat64s_test_warm_session(struct nat64s_env *env) {
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, CLIENT_PORT, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the session refresh SYN must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// Outbound translation: the SYN leaves as IPv4 with the pool address as
// its source, the remote as its destination, and its out-of-window source
// port translated into the window.
static int
test_outbound_creates_session(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 1000000000000ull);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, CLIENT_PORT, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the outbound SYN must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the outbound SYN must be translated");

	TEST_ASSERT(
		out->network_header.type ==
			rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4),
		"the translated packet must be IPv4"
	);
	struct rte_mbuf *mbuf = packet_to_mbuf(out);
	struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, out->network_header.offset
	);
	TEST_ASSERT_EQUAL(
		ipv4->src_addr,
		pool_addrs[0],
		"the source must be the pool address"
	);
	TEST_ASSERT_EQUAL(
		ipv4->dst_addr,
		remote_addr,
		"the destination must be the remote"
	);
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_tcp_hdr *, out->transport_header.offset
	);
	uint16_t translated_port = rte_be_to_cpu_16(tcp->src_port);
	env->allocated_port = translated_port;
	TEST_ASSERT(
		translated_port >= 1024 && translated_port < 4096,
		"an out-of-window source port must be translated into the "
		"window"
	);
	TEST_ASSERT(
		translated_port != CLIENT_PORT,
		"the client's out-of-window port must not be kept"
	);
	rte_pktmbuf_free(mbuf);

	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_TRANSLATED_V6_TO_V4),
		1,
		"the translation counter must count the SYN"
	);
	return TEST_SUCCESS;
}

// Return traffic: the reply finds the session through the wan table and
// leaves as IPv6 towards the client.
static int
test_return_uses_session(struct nat64s_env *env) {
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, env->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the return packet must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the return packet must be translated");

	TEST_ASSERT(
		out->network_header.type ==
			rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6),
		"the translated packet must be IPv6"
	);
	struct rte_mbuf *mbuf = packet_to_mbuf(out);
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, client_addr, 16) == 0,
		"the translated destination must be the client"
	);
	TEST_ASSERT(
		memcmp(ipv6->src_addr, nat64_prefix, 12) == 0,
		"the translated source must carry the NAT64 prefix"
	);
	struct rte_tcp_hdr *tcp6 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_tcp_hdr *, out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp6->dst_port),
		CLIENT_PORT,
		"the client's original port must be restored"
	);
	rte_pktmbuf_free(mbuf);

	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_TRANSLATED_V4_TO_V6),
		1,
		"the translation counter must count the reply"
	);
	return TEST_SUCCESS;
}

// The next reply finds the session again: it was refreshed, not consumed.
static int
test_session_refreshes(struct nat64s_env *env) {
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, env->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "a refreshed session must keep translating");
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// A tuple nobody registered is dropped.
static int
test_unknown_tuple_dropped(struct nat64s_env *env) {
	struct packet *reply = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, env->allocated_port, &reply),
		"build failed"
	);
	// Move the reply to a port no session holds.
	struct rte_mbuf *mbuf = packet_to_mbuf(reply);
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_tcp_hdr *, reply->transport_header.offset
	);
	tcp->dst_port = rte_cpu_to_be_16(env->allocated_port + 1);

	bool dropped = false;
	struct packet *out = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_run(env, reply, &out, &dropped), "run failed"
	);
	TEST_ASSERT_NULL(out, "an unknown tuple must not be translated");
	TEST_ASSERT(dropped, "an unknown tuple must be dropped");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_WAN_STATE_MISS),
		1,
		"the miss counter must count the unknown tuple"
	);
	return TEST_SUCCESS;
}

// A flow whose source port already lies in the window keeps it, and its
// return traffic restores it unchanged.
static int
test_in_window_port_kept(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 2000000000000ull);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2000, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "an in-window flow must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "an in-window flow must be translated");
	struct rte_mbuf *mbuf = packet_to_mbuf(out);
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_tcp_hdr *, out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->src_port),
		2000,
		"an in-window source port must be kept"
	);
	rte_pktmbuf_free(mbuf);

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, 2000, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the in-window reply must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// An ICMPv6 echo session is answered by its translated ICMPv4 reply:
// both ICMP families share one session protocol.
static int
test_icmp_echo_roundtrip(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 6000000000000ull);

	// Outbound echo request with an in-window id: the id passes through
	// untouched and the reply finds the session across the ICMP family
	// boundary.
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo(env, 2000, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the echo request must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the echo request must translate");
	struct rte_mbuf *m = packet_to_mbuf(out);
	struct rte_icmp_hdr *icmp4 = rte_pktmbuf_mtod_offset(
		m, struct rte_icmp_hdr *, out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		icmp4->icmp_type, ICMP_ECHO, "the request must become ICMP echo"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(icmp4->icmp_ident), 2000, "the id must survive"
	);
	rte_pktmbuf_free(m);

	// The reply arrives as ICMPv4 with the translated id: the session
	// was created with the ICMPv6 family number, so finding it proves
	// the shared session protocol.
	struct packet *reply = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_echo_reply(env, 2000, &reply), "build failed"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_run(env, reply, &out, &dropped), "run failed"
	);
	TEST_ASSERT(!dropped, "the echo reply must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the echo reply must translate back");
	m = packet_to_mbuf(out);
	struct yanet_icmp6_hdr *icmp6 = rte_pktmbuf_mtod_offset(
		m, struct yanet_icmp6_hdr *, out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		icmp6->icmp6_type,
		129,
		"the reply must become ICMPv6 echo reply"
	);
	rte_pktmbuf_free(m);
	return TEST_SUCCESS;
}

// Path-MTU discovery through the translator: an ICMPv4 Fragmentation
// Needed error from the remote reaches the client as an ICMPv6 Packet Too
// Big quoting the session's IPv6 direction.
static int
test_pmtud_error_translated(struct nat64s_env *env) {
	// Self-contained: refresh the session at this test's own timestamp,
	// later tests may have advanced the clock past its timeout.
	dataplane_ut_set_time_ns(env->ut, 7000000000000ull);
	struct packet *warm = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, CLIENT_PORT, &warm), "build failed"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_run(env, warm, &out, &dropped), "run failed"
	);
	TEST_ASSERT(!dropped, "the session refresh SYN must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));

	struct packet *in = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, env->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped, "a PMTUD error of a live session must not be dropped"
	);
	TEST_ASSERT_NOT_NULL(out, "a PMTUD error must be translated");

	TEST_ASSERT(
		out->network_header.type ==
			rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6),
		"the translated error must be IPv6"
	);
	struct rte_mbuf *mbuf = packet_to_mbuf(out);
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, client_addr, 16) == 0,
		"the error must be delivered to the client"
	);
	TEST_ASSERT(
		memcmp(ipv6->src_addr, nat64_prefix, 12) == 0,
		"the error must come from under the NAT64 prefix"
	);
	struct yanet_icmp6_hdr *icmp = rte_pktmbuf_mtod_offset(
		mbuf, struct yanet_icmp6_hdr *, out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		icmp->icmp6_type,
		2,
		"Fragmentation Needed must become Packet Too Big"
	);
	// The quoted packet keeps its direction, client -> remote, in IPv6:
	// the client side becomes the session's client address and the remote
	// side embeds under the prefix.
	struct rte_ipv6_hdr *emb = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, out->transport_header.offset + 8
	);
	TEST_ASSERT(
		memcmp(emb->src_addr, client_addr, 16) == 0,
		"the quoted client address must be the session's client"
	);
	TEST_ASSERT(
		memcmp(emb->dst_addr, nat64_prefix, 12) == 0 &&
			memcmp(&emb->dst_addr[12], &remote_addr, 4) == 0,
		"the quoted remote address must be prefix + remote"
	);
	// The client must recognize the quoted packet as its own: its source
	// port is the client's, not the translated one the remote saw.
	struct rte_tcp_hdr *emb_tcp = (struct rte_tcp_hdr *)(emb + 1);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(emb_tcp->src_port),
		CLIENT_PORT,
		"the quoted source port must be the client's own"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(emb_tcp->dst_port),
		REMOTE_PORT,
		"the quoted destination port must stay the remote's"
	);
	rte_pktmbuf_free(mbuf);
	return TEST_SUCCESS;
}

// A client-side error quotes the inbound direction of the session; it
// must still find the outbound-stored session and translate to IPv4.
static int
test_client_error_translated(struct nat64s_env *env) {
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big(env, CLIENT_PORT, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped, "a client error of a live session must not be dropped"
	);
	TEST_ASSERT_NOT_NULL(out, "a client error must be translated");
	TEST_ASSERT(
		out->network_header.type ==
			rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4),
		"the translated error must be IPv4"
	);
	struct rte_mbuf *mbuf = packet_to_mbuf(out);
	struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, out->network_header.offset
	);
	TEST_ASSERT_EQUAL(
		ipv4->dst_addr,
		remote_addr,
		"the error must be delivered to the remote"
	);
	TEST_ASSERT_EQUAL(
		ipv4->src_addr,
		pool_addrs[0],
		"the error must come from the pool address"
	);
	// The remote must recognize the quoted packet as the one it sent: it
	// came from the remote to the session's public address, its source
	// port is the remote's and its destination port the allocated one,
	// not the client's own. The quote left as IPv4, its header shrunk to
	// the IPv4 size.
	struct rte_ipv4_hdr *emb = rte_pktmbuf_mtod_offset(
		mbuf,
		struct rte_ipv4_hdr *,
		out->transport_header.offset + sizeof(struct rte_icmp_hdr)
	);
	TEST_ASSERT_EQUAL(
		emb->src_addr,
		remote_addr,
		"the quoted source address must be the remote"
	);
	TEST_ASSERT_EQUAL(
		emb->dst_addr,
		pool_addrs[0],
		"the quoted destination address must be the session's public "
		"one"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(emb->total_length),
		sizeof(struct rte_ipv4_hdr) + sizeof(struct rte_tcp_hdr),
		"the quoted packet must be sized to the TCP header it carries"
	);
	struct rte_tcp_hdr *emb_tcp = (struct rte_tcp_hdr *)(emb + 1);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(emb_tcp->src_port),
		REMOTE_PORT,
		"the quoted source port must stay the remote's"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(emb_tcp->dst_port),
		env->allocated_port,
		"the quoted destination port must be the allocated one"
	);
	rte_pktmbuf_free(mbuf);
	return TEST_SUCCESS;
}

// An error quoting a tuple nobody registered is dropped.
static int
test_error_unknown_tuple_dropped(struct nat64s_env *env) {
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, env->allocated_port + 7, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(out, "an unknown quoted tuple must not be translated");
	TEST_ASSERT(dropped, "an unknown quoted tuple must be dropped");
	return TEST_SUCCESS;
}

// The same client endpoint starts from one external identity towards
// every destination.
//
// A second destination's SYN leaves with the first session's address and
// port, as long as that identity is free towards it.
static int
test_external_identity_derives_from_client_endpoint(struct nat64s_env *env) {
	// Two fresh destinations, so the main session is left alone.
	const uint8_t remote2[4] = {192, 0, 2, 99};
	const uint8_t remote3[4] = {192, 0, 2, 100};

	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to(env, CLIENT_PORT, remote2, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the first SYN must not be dropped");
	struct rte_mbuf *first_mbuf = packet_to_mbuf(out);
	struct rte_tcp_hdr *first_tcp = rte_pktmbuf_mtod_offset(
		first_mbuf, struct rte_tcp_hdr *, out->transport_header.offset
	);
	uint16_t first_port = rte_be_to_cpu_16(first_tcp->src_port);
	struct rte_ipv4_hdr *first_ip4 = rte_pktmbuf_mtod_offset(
		first_mbuf, struct rte_ipv4_hdr *, out->network_header.offset
	);
	uint32_t first_src = first_ip4->src_addr;
	rte_pktmbuf_free(first_mbuf);

	// Same client endpoint, another destination.
	struct packet *second = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to(env, CLIENT_PORT, remote3, &second),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_run(env, second, &out, &dropped), "run failed"
	);
	TEST_ASSERT(!dropped, "the second SYN must not be dropped");
	struct rte_mbuf *second_mbuf = packet_to_mbuf(out);
	struct rte_tcp_hdr *second_tcp = rte_pktmbuf_mtod_offset(
		second_mbuf, struct rte_tcp_hdr *, out->transport_header.offset
	);
	struct rte_ipv4_hdr *second_ip4 = rte_pktmbuf_mtod_offset(
		second_mbuf, struct rte_ipv4_hdr *, out->network_header.offset
	);
	TEST_ASSERT_EQUAL(
		second_ip4->src_addr,
		first_src,
		"the same client endpoint must keep its external address"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(second_tcp->src_port),
		first_port,
		"the same client endpoint must keep its external port"
	);
	rte_pktmbuf_free(second_mbuf);
	return TEST_SUCCESS;
}

// Several prefixes on one config: a flow under the second prefix keeps
// it — the return packet's translated source embeds under that prefix,
// not the first one.
static int
test_session_keeps_own_prefix(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 5000000000000ull);

	// A SYN whose destination embeds under the second prefix.
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to2(env, CLIENT_PORT, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped, "the SYN under the second prefix must not be dropped"
	);
	TEST_ASSERT_NOT_NULL(
		out, "the SYN under the second prefix must translate"
	);

	// The return packet for that session: its translated IPv6 source
	// must embed under the second prefix.
	struct packet *reply = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, env->allocated_port, &reply),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_run(env, reply, &out, &dropped), "run failed"
	);
	TEST_ASSERT(!dropped, "the reply must not be dropped");
	struct rte_mbuf *mbuf = packet_to_mbuf(out);
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->src_addr, prefixes[1], 12) == 0,
		"the return source must embed under the session's own prefix"
	);
	TEST_ASSERT(
		memcmp(ipv6->src_addr, prefixes[0], 12) != 0,
		"the return source must not fall back to the first prefix"
	);
	rte_pktmbuf_free(mbuf);
	return TEST_SUCCESS;
}

// The simultaneous open of RFC 6146 3.5.2.2: a return SYN without an
// ACK establishes the session too.
static int
test_reverse_syn_establishes(struct nat64s_env *env) {
	env->config->timeouts.tcp_transitory = 30;
	env->config->timeouts.tcp_established = 300;

	dataplane_ut_set_time_ns(env->ut, 4000000000000ull);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, CLIENT_PORT, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// A return SYN with no ACK: the simultaneous open.
	struct packet *reply = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, env->allocated_port, &reply),
		"build failed"
	);
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(reply),
		struct rte_tcp_hdr *,
		reply->transport_header.offset
	);
	tcp->tcp_flags = RTE_TCP_SYN_FLAG;
	TEST_ASSERT_SUCCESS(
		nat64s_run(env, reply, &out, &dropped), "run failed"
	);
	TEST_ASSERT(!dropped, "the reverse SYN must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Past the transitory timeout the session must still answer: the
	// reverse SYN latched it.
	dataplane_ut_set_time_ns(
		env->ut, 4000000000000ull + 60ull * 1000000000ull
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, env->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"a simultaneous-open session must outlive the transitory "
		"timeout"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	env->config->timeouts.tcp_transitory = 300;
	env->config->timeouts.tcp_established = 300;
	return TEST_SUCCESS;
}

// The established latch: a return SYN-ACK moves the session onto the
// established timeout, so it outlives the transitory one.
static int
test_established_latch(struct nat64s_env *env) {
	// Short transitory timeout, long established one.
	env->config->timeouts.tcp_transitory = 30;
	env->config->timeouts.tcp_established = 300;

	dataplane_ut_set_time_ns(env->ut, 3000000000000ull);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, CLIENT_PORT, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The SYN-ACK return carries the remote's SYN: the session latches.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, env->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN-ACK must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Past the transitory timeout the session must still answer: the
	// remote's SYN latched it onto the established one.
	dataplane_ut_set_time_ns(
		env->ut, 3000000000000ull + 60ull * 1000000000ull
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, env->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"an established session must outlive the transitory timeout"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Restore the suite's timeouts.
	env->config->timeouts.tcp_established = 300;
	env->config->timeouts.tcp_transitory = 300;
	return TEST_SUCCESS;
}

// Set the TCP flags of a packet built by one of the TCP builders.
static void
nat64s_test_set_tcp_flags(struct packet *packet, uint8_t flags) {
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(packet),
		struct rte_tcp_hdr *,
		packet->transport_header.offset
	);
	tcp->tcp_flags = flags;
}

// The identity of one established test session: the client's own port and
// the translated port the remote sees, which its return segments target.
struct nat64s_test_session {
	uint16_t client_port;
	uint16_t allocated_port;
};

// Open a session for the client port: its SYN goes out, and the remote
// has not answered yet. The translated port is read off the outbound
// packet.
static int
nat64s_open_session(
	struct nat64s_env *env,
	uint64_t now,
	uint16_t client_port,
	struct nat64s_test_session *session
) {
	dataplane_ut_set_time_ns(env->ut, now);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, client_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the SYN must be translated");
	struct rte_tcp_hdr *out_tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	session->client_port = client_port;
	session->allocated_port = rte_be_to_cpu_16(out_tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// Establish a session for the client port: a SYN out, its SYN-ACK back.
static int
nat64s_establish_session(
	struct nat64s_env *env,
	uint64_t now,
	uint16_t client_port,
	struct nat64s_test_session *session
) {
	TEST_ASSERT_SUCCESS(
		nat64s_open_session(env, now, client_port, session), "open"
	);

	dataplane_ut_set_time_ns(env->ut, now);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, session->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN-ACK must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// Run one built packet of a session through the pipeline. Returns 1
// when the translator forwarded it, 0 when it dropped it.
static int
nat64s_forward(struct nat64s_env *env, struct packet *in) {
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	if (out != NULL) {
		rte_pktmbuf_free(packet_to_mbuf(out));
	}
	return dropped ? 0 : 1;
}

// One TCP segment of the session at the given time, client to remote or
// back. Returns 1 when the translator forwarded it, 0 when it dropped it.
static int
nat64s_send_segment_at(
	struct nat64s_env *env,
	uint64_t now,
	const struct nat64s_test_session *session,
	bool from_client,
	uint8_t flags
) {
	dataplane_ut_set_time_ns(env->ut, now);
	struct packet *in = NULL;
	if (from_client) {
		TEST_ASSERT_SUCCESS(
			nat64s_make_v6_syn(env, session->client_port, &in),
			"build failed"
		);
	} else {
		TEST_ASSERT_SUCCESS(
			nat64s_make_v4_reply(env, session->allocated_port, &in),
			"build failed"
		);
	}
	nat64s_test_set_tcp_flags(in, flags);
	return nat64s_forward(env, in);
}

// Open a UDP session for the client port: one datagram goes out. The
// translated port is read off the outbound packet.
static int
nat64s_open_udp(
	struct nat64s_env *env,
	uint64_t now,
	uint16_t client_port,
	struct nat64s_test_session *session
) {
	dataplane_ut_set_time_ns(env->ut, now);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_udp(env, client_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the datagram must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the datagram must be translated");
	struct rte_udp_hdr *udp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_udp_hdr *,
		out->transport_header.offset
	);
	session->client_port = client_port;
	session->allocated_port = rte_be_to_cpu_16(udp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// One UDP datagram of the session at the given time, client to remote or
// back. Returns 1 when the translator forwarded it, 0 when it dropped it.
static int
nat64s_send_udp_at(
	struct nat64s_env *env,
	uint64_t now,
	const struct nat64s_test_session *session,
	bool from_client
) {
	dataplane_ut_set_time_ns(env->ut, now);
	struct packet *in = NULL;
	if (from_client) {
		TEST_ASSERT_SUCCESS(
			nat64s_make_v6_udp(env, session->client_port, &in),
			"build failed"
		);
	} else {
		TEST_ASSERT_SUCCESS(
			nat64s_make_v4_udp_reply(
				env, session->allocated_port, &in
			),
			"build failed"
		);
	}
	return nat64s_forward(env, in);
}

// Open an echo session for the client's identifier: one request goes
// out. The identifier it left with is what the remote's replies target.
static int
nat64s_open_echo(
	struct nat64s_env *env,
	uint64_t now,
	uint16_t ident,
	uint16_t *translated
) {
	dataplane_ut_set_time_ns(env->ut, now);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo(env, ident, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the echo request must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the echo request must be translated");
	struct rte_icmp_hdr *icmp4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_icmp_hdr *,
		out->transport_header.offset
	);
	*translated = rte_be_to_cpu_16(icmp4->icmp_ident);
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// One echo reply of the session at the given time, from the remote.
// Returns 1 when the translator forwarded it, 0 when it dropped it.
static int
nat64s_send_echo_reply_at(
	struct nat64s_env *env, uint64_t now, uint16_t translated
) {
	dataplane_ut_set_time_ns(env->ut, now);
	struct packet *in = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_echo_reply(env, translated, &in), "build failed"
	);
	return nat64s_forward(env, in);
}

// A half-closed session keeps its established lifetime: RFC 6146
// 3.5.2.2 keeps the session alive for the half that may still carry data,
// so one end's FIN alone must not start the transitory timer. Covered in
// both orders on separate sessions, since each side's refresh path
// decides on its own.
static int
test_half_close_keeps_established(struct nat64s_env *env) {
	env->config->timeouts.tcp_established = 300;
	env->config->timeouts.tcp_transitory = 30;

	const uint64_t base = 8000000000000ull;
	const uint64_t step = 1000000000000ull;
	const uint64_t idle = 120ull * 1000000000ull;
	struct nat64s_test_session session = {0};

	// The client closes its half; long after, the remote's still-open
	// half must still reach the client.
	TEST_ASSERT_SUCCESS(
		nat64s_establish_session(env, base, 2001, &session), "establish"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 1 * 1000000000ull,
			&session,
			true,
			RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the client's FIN must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env, base + idle, &session, false, RTE_TCP_ACK_FLAG
		) == 1,
		"a session only the client closed must keep its established "
		"timeout"
	);

	// The other order: the remote closes first, the client keeps
	// talking.
	TEST_ASSERT_SUCCESS(
		nat64s_establish_session(env, base + step, 2002, &session),
		"establish"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + step + 1 * 1000000000ull,
			&session,
			false,
			RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the remote's FIN must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + step + idle,
			&session,
			true,
			RTE_TCP_ACK_FLAG
		) == 1,
		"a session only the remote closed must keep its established "
		"timeout"
	);

	env->config->timeouts.tcp_established = 300;
	env->config->timeouts.tcp_transitory = 300;
	return TEST_SUCCESS;
}

// Both ends closed: the session moves to the transitory timeout and
// expires soon after, releasing its external tuple while an established
// session with the same idle time would have lived on. Covered in both
// orders on separate sessions.
static int
test_full_close_goes_transitory(struct nat64s_env *env) {
	env->config->timeouts.tcp_established = 300;
	env->config->timeouts.tcp_transitory = 30;

	const uint64_t base = 9000000000000ull;
	const uint64_t step = 1000000000000ull;
	const uint64_t sec = 1000000000ull;
	struct nat64s_test_session session = {0};

	for (int client_first = 1; client_first >= 0; --client_first) {
		const uint64_t at = client_first ? base : base + step;
		TEST_ASSERT_SUCCESS(
			nat64s_establish_session(
				env, at, client_first ? 2003 : 2004, &session
			),
			"establish"
		);
		const bool first_fin = client_first;
		const bool second_fin = !client_first;

		TEST_ASSERT(
			nat64s_send_segment_at(
				env,
				at + 1 * sec,
				&session,
				first_fin,
				RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
			) == 1,
			"the first FIN must be translated"
		);
		// One FIN alone is not enough: past the transitory timeout the
		// session must still answer.
		TEST_ASSERT(
			nat64s_send_segment_at(
				env,
				at + 60 * sec,
				&session,
				second_fin,
				RTE_TCP_ACK_FLAG
			) == 1,
			"one FIN must not yet start the transitory timeout"
		);

		TEST_ASSERT(
			nat64s_send_segment_at(
				env,
				at + 61 * sec,
				&session,
				second_fin,
				RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
			) == 1,
			"the second FIN must be translated"
		);
		TEST_ASSERT(
			nat64s_send_segment_at(
				env,
				at + 61 * sec + 60 * sec,
				&session,
				second_fin,
				RTE_TCP_ACK_FLAG
			) == 0,
			"a session both ends closed must expire on the "
			"transitory "
			"timeout"
		);
	}

	env->config->timeouts.tcp_established = 300;
	env->config->timeouts.tcp_transitory = 300;
	return TEST_SUCCESS;
}

// A UDP session translates like a TCP one: the client's datagram leaves
// under a port of the window, the remote's reply returns to the client's
// own port, and a reply to a port no session holds is dropped.
static int
test_udp_session_translates(struct nat64s_env *env) {
	const uint64_t base = 12000000000000ull;
	dataplane_ut_set_time_ns(env->ut, base);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	// The client's port lies outside the window, so the session is
	// rewritten into it.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_udp(env, CLIENT_PORT, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the datagram must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the datagram must be translated");
	struct rte_udp_hdr *out_udp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_udp_hdr *,
		out->transport_header.offset
	);
	uint16_t allocated = rte_be_to_cpu_16(out_udp->src_port);
	TEST_ASSERT(
		allocated >= 1024 && allocated < 4096,
		"the datagram must leave under a port of the window"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(out_udp->dst_port),
		REMOTE_PORT,
		"the remote's port must be kept"
	);
	TEST_ASSERT_EQUAL(
		out->network_header.type,
		rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4),
		"the datagram must be translated to IPv4"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The remote's reply returns to the client's own port.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_udp_reply(env, allocated, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the reply must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the reply must be translated");
	struct rte_udp_hdr *reply_udp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_udp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(reply_udp->dst_port),
		CLIENT_PORT,
		"the reply must return to the client's own port"
	);
	TEST_ASSERT_EQUAL(
		out->network_header.type,
		rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6),
		"the reply must be translated back to IPv6"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// A reply to a port no session holds is dropped.
	uint16_t orphan = allocated == 1024 ? 1025 : 1024;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_udp_reply(env, orphan, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out, "a reply to a port no session holds must not be translated"
	);
	TEST_ASSERT(
		dropped, "a reply to a port no session holds must be dropped"
	);

	return TEST_SUCCESS;
}

// A reset parks an established session on the transitory lifetime, from
// either end alone: RFC 6146 3.5.2.2 moves the session to its transitory
// state on a RST, and does not wait for both ends to close. Another reset
// keeps it parked, so the session expires on the transitory timeout
// counted from the last of them. Covered from both ends on separate
// sessions, since each side's refresh path decides on its own.
static int
test_reset_parks_established_session(struct nat64s_env *env) {
	env->config->timeouts.tcp_established = 300;
	env->config->timeouts.tcp_transitory = 30;

	const uint64_t base = 9500000000000ull;
	const uint64_t step = 1000000000000ull;
	const uint64_t sec = 1000000000ull;
	struct nat64s_test_session session = {0};

	for (int from_client = 1; from_client >= 0; --from_client) {
		const uint64_t at = from_client ? base : base + step;
		TEST_ASSERT_SUCCESS(
			nat64s_establish_session(
				env, at, from_client ? 2005 : 2006, &session
			),
			"establish"
		);
		TEST_ASSERT(
			nat64s_send_segment_at(
				env,
				at + 1 * sec,
				&session,
				from_client,
				RTE_TCP_RST_FLAG | RTE_TCP_ACK_FLAG
			) == 1,
			"the reset must be translated"
		);
		// Another reset keeps the session where the first one put it.
		TEST_ASSERT(
			nat64s_send_segment_at(
				env,
				at + 25 * sec,
				&session,
				from_client,
				RTE_TCP_RST_FLAG | RTE_TCP_ACK_FLAG
			) == 1,
			"a second reset must be translated"
		);
		// Half a minute past the second reset, the session is gone.
		TEST_ASSERT(
			nat64s_send_segment_at(
				env,
				at + 56 * sec,
				&session,
				!from_client,
				RTE_TCP_ACK_FLAG
			) == 0,
			"a reset session must expire on the transitory timeout"
		);
	}

	env->config->timeouts.tcp_established = 300;
	env->config->timeouts.tcp_transitory = 300;
	return TEST_SUCCESS;
}

// A segment that is not a reset ends the parking: RFC 6146 3.5.2.2 moves
// a transitory session back on any packet but a RST, as a peer that keeps
// sending has not taken the reset. Data restores the established
// lifetime, and a FIN the half-closed one: neither ages on the
// transitory timeout as a session both ends closed does.
static int
test_segment_after_reset_restores_lifetime(struct nat64s_env *env) {
	env->config->timeouts.tcp_established = 300;
	env->config->timeouts.tcp_transitory = 30;

	const uint64_t base = 9700000000000ull;
	const uint64_t step = 1000000000000ull;
	const uint64_t sec = 1000000000ull;
	struct nat64s_test_session session = {0};

	// The client's data after the remote's reset: established again, so
	// the session lives on for the established timeout.
	TEST_ASSERT_SUCCESS(
		nat64s_establish_session(env, base, 2007, &session), "establish"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 1 * sec,
			&session,
			false,
			RTE_TCP_RST_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the remote's reset must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env, base + 25 * sec, &session, true, RTE_TCP_ACK_FLAG
		) == 1,
		"the client's data after a reset must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env, base + 300 * sec, &session, false, RTE_TCP_ACK_FLAG
		) == 1,
		"data after a reset must restore the established timeout"
	);

	// The remote's FIN after the client's reset: half closed, and the
	// client's open half keeps its lifetime.
	TEST_ASSERT_SUCCESS(
		nat64s_establish_session(env, base + step, 2008, &session),
		"establish"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + step + 1 * sec,
			&session,
			true,
			RTE_TCP_RST_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the client's reset must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + step + 25 * sec,
			&session,
			false,
			RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the remote's FIN after a reset must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + step + 125 * sec,
			&session,
			true,
			RTE_TCP_ACK_FLAG
		) == 1,
		"a FIN after a reset must leave the session half closed"
	);

	// The other order: the client's FIN after the remote's reset.
	TEST_ASSERT_SUCCESS(
		nat64s_establish_session(env, base + 2 * step, 2009, &session),
		"establish"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 2 * step + 1 * sec,
			&session,
			false,
			RTE_TCP_RST_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the remote's reset must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 2 * step + 25 * sec,
			&session,
			true,
			RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the client's FIN after a reset must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 2 * step + 125 * sec,
			&session,
			false,
			RTE_TCP_ACK_FLAG
		) == 1,
		"a FIN after a reset must leave the session half closed"
	);

	env->config->timeouts.tcp_established = 300;
	env->config->timeouts.tcp_transitory = 300;
	return TEST_SUCCESS;
}

// A reset does not touch a session the remote has not answered: RFC 6146
// 3.5.2.2 leaves a session still being opened as it is on every packet
// but the remote's SYN, so a reset neither ends the session nor moves it
// to another lifetime. It goes on aging on the transitory timeout,
// refreshed like any segment.
static int
test_reset_leaves_unanswered_session_alone(struct nat64s_env *env) {
	env->config->timeouts.tcp_transitory = 30;

	const uint64_t base = 9900000000000ull;
	const uint64_t sec = 1000000000ull;
	struct nat64s_test_session session = {0};

	TEST_ASSERT_SUCCESS(
		nat64s_open_session(env, base, 2010, &session), "open"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 1 * sec,
			&session,
			false,
			RTE_TCP_RST_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the remote's reset must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env, base + 25 * sec, &session, false, RTE_TCP_ACK_FLAG
		) == 1,
		"a reset must not end an unanswered session"
	);
	// Half a minute past that segment, the session is gone: the reset
	// moved it to no longer lifetime.
	TEST_ASSERT(
		nat64s_send_segment_at(
			env, base + 56 * sec, &session, false, RTE_TCP_ACK_FLAG
		) == 0,
		"an unanswered session must expire on the transitory timeout, "
		"a reset or not"
	);

	env->config->timeouts.tcp_transitory = 300;
	return TEST_SUCCESS;
}

// A SYN from the client opens a new connection on the tuple: whatever
// closed the one before, both halves, is forgotten, and the session ages
// as the new connection runs, for as long as that one does.
static int
test_syn_reopens_closed_session(struct nat64s_env *env) {
	env->config->timeouts.tcp_transitory = 30;
	env->config->timeouts.tcp_established = 300;

	const uint64_t base = 10100000000000ull;
	const uint64_t sec = 1000000000ull;
	struct nat64s_test_session session = {0};

	// The first connection is established, then closed by both ends.
	TEST_ASSERT_SUCCESS(
		nat64s_establish_session(env, base, 2005, &session), "establish"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 1 * sec,
			&session,
			true,
			RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the client's FIN must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 2 * sec,
			&session,
			false,
			RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the remote's FIN must be translated"
	);

	// Ten seconds in, a new connection opens on the same tuple.
	TEST_ASSERT(
		nat64s_send_segment_at(
			env, base + 10 * sec, &session, true, RTE_TCP_SYN_FLAG
		) == 1,
		"the new connection's SYN must be translated"
	);
	// Forty seconds later, past the transitory timeout and short of
	// the established one, its answer still arrives: the SYN's own
	// refresh already carried the established lifetime.
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 50 * sec,
			&session,
			false,
			RTE_TCP_SYN_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the new connection's answer must arrive past the transitory "
		"timeout"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env, base + 50 * sec, &session, true, RTE_TCP_ACK_FLAG
		) == 1,
		"the new connection's acknowledgement must be translated"
	);

	// Thirty-one seconds after its acknowledgement, the new connection
	// still answers: it ages as established, not as the closed
	// connection before it.
	TEST_ASSERT(
		nat64s_send_segment_at(
			env, base + 81 * sec, &session, false, RTE_TCP_ACK_FLAG
		) == 1,
		"a reopened session must age on the established timeout"
	);

	env->config->timeouts.tcp_transitory = 300;
	env->config->timeouts.tcp_established = 300;
	return TEST_SUCCESS;
}

// An active flow survives well into its timeout window: every reply
// refreshed the wan entry.
static int
test_session_survives_refresh_window(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(
		env->ut, 1000000000000ull + 60ull * 1000000000ull
	);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, env->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped, "a refreshed session must outlive half its timeout"
	);
	TEST_ASSERT_NOT_NULL(out, "a refreshed session must keep translating");
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// Once the refreshed TTL has passed with no traffic, the wan table no
// longer answers and the reply drops.
static int
test_session_expires(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(
		env->ut,
		1000000000000ull + 60ull * 1000000000ull +
			301ull * 1000000000ull
	);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, env->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(out, "an expired session must not translate");
	TEST_ASSERT(dropped, "an expired session must drop its reply");
	return TEST_SUCCESS;
}

// Move the tail of a built TCP packet's header into a second segment,
// keeping the given number of its leading bytes in the first.
//
// The first segment's tailroom past them is dirtied: a header field the
// module or the translation read or wrote there instead of in the second
// segment shows.
static int
nat64s_test_split_tcp_header(
	struct nat64s_env *env, struct packet *packet, size_t kept
) {
	struct rte_mbuf *head = packet_to_mbuf(packet);
	const size_t moved = sizeof(struct rte_tcp_hdr) - kept;
	struct rte_mbuf *rest = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(rest, "dataplane_ut_alloc_mbuf returned NULL");

	uint8_t *rest_data = (uint8_t *)rte_pktmbuf_append(rest, moved);
	TEST_ASSERT_NOT_NULL(rest_data, "packet payload allocation failed");
	memcpy(rest_data,
	       rte_pktmbuf_mtod_offset(
		       head, uint8_t *, packet->transport_header.offset
	       ) + kept,
	       moved);
	TEST_ASSERT_EQUAL(
		rte_pktmbuf_trim(head, (uint16_t)moved),
		0,
		"trimming the head segment failed"
	);

	TEST_ASSERT(
		rte_pktmbuf_tailroom(head) >= 32,
		"the head segment has no tailroom to dirty"
	);
	memset(rte_pktmbuf_mtod_offset(
		       head, uint8_t *, rte_pktmbuf_data_len(head)
	       ),
	       0xff,
	       32);
	TEST_ASSERT_EQUAL(
		rte_pktmbuf_chain(head, rest), 0, "chaining the segments failed"
	);
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	return TEST_SUCCESS;
}

// A client's own ACK does not establish its session (RFC 6146 3.5.2.2).
//
// Until the remote answers, the session ages on the transitory timeout
// whatever its client sends after the SYN.
static int
test_client_ack_keeps_init_lifetime(struct nat64s_env *env) {
	// Short transitory timeout, long established one.
	env->config->timeouts.tcp_transitory = 30;
	env->config->timeouts.tcp_established = 300;

	dataplane_ut_set_time_ns(env->ut, 3500000000000ull);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2016, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t allocated_port = rte_be_to_cpu_16(tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The client's ACK, the remote having answered nothing: forwarded
	// like any other packet of the session.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2016, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the client's ACK must be translated");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Past the transitory timeout the session is gone, as one the remote
	// never answered.
	dataplane_ut_set_time_ns(
		env->ut, 3500000000000ull + 60ull * 1000000000ull
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out,
		"a session the remote never answered must keep the general "
		"timeout"
	);
	TEST_ASSERT(dropped, "the reply to an expired session must be dropped");

	// Restore the suite's timeouts.
	env->config->timeouts.tcp_transitory = 300;
	env->config->timeouts.tcp_established = 300;
	return TEST_SUCCESS;
}

// Only the remote's SYN establishes a session (RFC 6146 3.5.2.2).
//
// The remote's refusal of the connection, a reset carrying an ACK, is
// forwarded but leaves the session on the transitory timeout.
static int
test_remote_reset_does_not_establish(struct nat64s_env *env) {
	// Short transitory timeout, long established one.
	env->config->timeouts.tcp_transitory = 30;
	env->config->timeouts.tcp_established = 300;

	dataplane_ut_set_time_ns(env->ut, 3600000000000ull);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2019, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t allocated_port = rte_be_to_cpu_16(tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The remote's reset of the connection: forwarded like any other
	// packet of the session.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated_port, &in), "build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_RST_FLAG | RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the remote's reset must be translated");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Past the transitory timeout the session is gone, as one the remote
	// never answered with a SYN.
	dataplane_ut_set_time_ns(
		env->ut, 3600000000000ull + 60ull * 1000000000ull
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out,
		"a session the remote answered without a SYN must keep the "
		"transitory timeout"
	);
	TEST_ASSERT(dropped, "the reply to an expired session must be dropped");

	// Restore the suite's timeouts.
	env->config->timeouts.tcp_transitory = 300;
	env->config->timeouts.tcp_established = 300;
	return TEST_SUCCESS;
}

// Whether a table holds a live entry under the key.
static bool
nat64s_test_entry_live(fwtable_t *table, uint64_t now, const void *key) {
	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	bool live =
		fwtable_lookup(table, now, key, &found, &lock, &from_stale) >=
		0;
	if (lock != NULL) {
		rwlock_read_unlock(lock);
	}
	return live;
}

// Latch the entry a key names in one of the session tables as
// established, by hand.
//
// That is the half-state a packet of the session's other side leaves
// between another packet's lookup and its insert, which one worker
// cannot produce by interleaving.
static int
nat64s_test_latch(fwtable_t *table, uint64_t now, const void *key) {
	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	TEST_ASSERT(
		fwtable_lookup(table, now, key, &found, &lock, &from_stale) >=
			0,
		"the entry to latch must exist"
	);
	((struct nat64state_value *)found)->tcp_established = true;
	if (lock != NULL) {
		rwlock_read_unlock(lock);
	}
	return TEST_SUCCESS;
}

// Latch the closing halves of the entry a key names in one of the
// session tables, by hand.
//
// That is the half-state a FIN of the session's other side leaves between
// another packet's lookup and its insert, which one worker cannot produce
// by interleaving.
static int
nat64s_test_latch_close(
	fwtable_t *table,
	uint64_t now,
	const void *key,
	bool lan_closed,
	bool wan_closed
) {
	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	TEST_ASSERT(
		fwtable_lookup(table, now, key, &found, &lock, &from_stale) >=
			0,
		"the entry to latch must exist"
	);
	((struct nat64state_value *)found)->lan_closed = lan_closed;
	((struct nat64state_value *)found)->wan_closed = wan_closed;
	if (lock != NULL) {
		rwlock_read_unlock(lock);
	}
	return TEST_SUCCESS;
}

// Check that a session table holds a live entry under the key which
// records the given closing halves.
static int
nat64s_test_assert_close(
	fwtable_t *table,
	uint64_t now,
	const void *key,
	bool lan_closed,
	bool wan_closed
) {
	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	bool live =
		fwtable_lookup(table, now, key, &found, &lock, &from_stale) >=
		0;
	struct nat64state_value value = {0};
	if (live) {
		value = *(const struct nat64state_value *)found;
	}
	if (lock != NULL) {
		rwlock_read_unlock(lock);
	}
	TEST_ASSERT(live, "the entry must be live");
	TEST_ASSERT_EQUAL(
		value.lan_closed,
		lan_closed,
		"the entry must record the client's close as %d",
		lan_closed
	);
	TEST_ASSERT_EQUAL(
		value.wan_closed,
		wan_closed,
		"the entry must record the remote's close as %d",
		wan_closed
	);
	return TEST_SUCCESS;
}

// Check that a session table holds a live entry under the key which
// records the given time of creation and time of last refresh.
static int
nat64s_test_assert_times(
	fwtable_t *table,
	uint64_t now,
	const void *key,
	uint64_t created,
	uint64_t updated
) {
	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	bool live =
		fwtable_lookup(table, now, key, &found, &lock, &from_stale) >=
		0;
	struct nat64state_value value = {0};
	if (live) {
		value = *(const struct nat64state_value *)found;
	}
	if (lock != NULL) {
		rwlock_read_unlock(lock);
	}
	TEST_ASSERT(live, "the entry must be live");
	TEST_ASSERT_EQUAL(
		value.created_at,
		created,
		"the entry must record when its session was created"
	);
	TEST_ASSERT_EQUAL(
		value.updated_at,
		updated,
		"the entry must record its last refresh"
	);
	return TEST_SUCCESS;
}

// Expire the entry a key names by hand: from the given time on it stands
// as gone, while the other half of its session does not.
//
// That is the half-state left behind when a packet's refresh lands in one
// of the two tables and fails in the other, which one worker cannot
// produce by interleaving. An entry expires with the deadline of its slot.
static int
nat64s_test_expire_entry(fwtable_t *table, uint64_t now, const void *key) {
	fwmap_t *layer = ATOMIC_ADDR_OF(&table->head);
	TEST_ASSERT_NOT_NULL(layer, "the table must have a layer");
	rwlock_t *lock = NULL;
	struct fwmap_entry_discovery entry =
		fwmap_entry_discover(layer, now, key, &lock);
	if (entry.matched) {
		entry.bucket->deadline[entry.slot] = now;
	}
	rwlock_write_unlock(lock);
	TEST_ASSERT(entry.matched, "the entry to expire must exist");
	return TEST_SUCCESS;
}

// The lan key of the TCP session a client port opens towards the remote.
static struct nat64state_lan_key
nat64s_test_lan_key(uint16_t client_port) {
	struct nat64state_lan_key key = {
		.hdr = {.proto = IPPROTO_TCP,
			.src_port = client_port,
			.dst_port = REMOTE_PORT},
	};
	memcpy(key.src_addr, client_addr, sizeof(key.src_addr));
	memcpy(key.dst_addr, nat64_prefix, NAT64S_PREFIX_LEN);
	memcpy(key.dst_addr + NAT64S_PREFIX_LEN, remote4, sizeof(remote4));
	return key;
}

// The wan key of that session, from the port it was translated to.
static struct nat64state_wan_key
nat64s_test_wan_key(uint16_t allocated_port) {
	return (struct nat64state_wan_key){
		.hdr = {.proto = IPPROTO_TCP,
			.src_port = allocated_port,
			.dst_port = REMOTE_PORT},
		.local_addr = pool_addrs[0],
		.remote_addr = remote_addr,
	};
}

// A client packet that finds the wan entry latched, though it read the
// session as not established, refreshes on the established timeout.
//
// Otherwise the session ages out as one the remote never answered: past
// the transitory timeout neither side's packet would find it.
static int
test_latched_wan_entry_holds_client_refresh(struct nat64s_env *env) {
	// Short transitory timeout, long established one.
	env->config->timeouts.tcp_transitory = 30;
	env->config->timeouts.tcp_established = 300;

	const uint64_t base = 3700000000000ull;
	const uint64_t sec = 1000000000ull;
	dataplane_ut_set_time_ns(env->ut, base);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2023, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t allocated_port = rte_be_to_cpu_16(tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	struct nat64state_wan_key wan_key = nat64s_test_wan_key(allocated_port);
	TEST_ASSERT_SUCCESS(
		nat64s_test_latch(
			fwstate_map_nat64_object_wan_table(&env->map->cp_object
			),
			base,
			&wan_key
		),
		"latch failed"
	);

	// The client's ACK, which read the session as not established.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2023, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the client's ACK must be translated");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Past the transitory timeout the client's entry still stands on its
	// own, then the remote's on its own.
	dataplane_ut_set_time_ns(env->ut, base + 60 * sec);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2023, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"the client's entry must outlive the transitory timeout once "
		"established"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated_port, &in), "build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"the session must outlive the transitory timeout once "
		"established"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Restore the suite's timeouts.
	env->config->timeouts.tcp_transitory = 300;
	env->config->timeouts.tcp_established = 300;
	return TEST_SUCCESS;
}

// A return packet that finds the lan entry latched, though it read the
// session as not established, refreshes it on the established timeout.
//
// Otherwise the client's entry dies with the transitory timeout while the
// session is established, and the client's next packet is dropped as a
// new flow.
static int
test_latched_lan_entry_holds_return_refresh(struct nat64s_env *env) {
	// Short transitory timeout, long established one.
	env->config->timeouts.tcp_transitory = 30;
	env->config->timeouts.tcp_established = 300;

	const uint64_t base = 3800000000000ull;
	const uint64_t sec = 1000000000ull;
	dataplane_ut_set_time_ns(env->ut, base);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2024, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t allocated_port = rte_be_to_cpu_16(tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	struct nat64state_lan_key lan_key = nat64s_test_lan_key(2024);
	TEST_ASSERT_SUCCESS(
		nat64s_test_latch(
			fwstate_map_nat64_object_lan_table(&env->map->cp_object
			),
			base,
			&lan_key
		),
		"latch failed"
	);

	// The remote's plain ACK, which read the session as not established
	// and establishes nothing by itself.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated_port, &in), "build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the remote's ACK must be translated");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Past the transitory timeout the client's ACK still finds its entry.
	dataplane_ut_set_time_ns(env->ut, base + 60 * sec);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2024, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"the client's entry must outlive the transitory timeout once "
		"the "
		"session is established"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Restore the suite's timeouts.
	env->config->timeouts.tcp_transitory = 300;
	env->config->timeouts.tcp_established = 300;
	return TEST_SUCCESS;
}
// A session outlives the client's silence: return traffic alone keeps
// the client's entry alive.
//
// A client that stayed quiet past the transitory timeout still finds its
// session, instead of being taken for a new flow and dropped by the
// SYN-only rule.
static int
test_return_traffic_keeps_lan_entry(struct nat64s_env *env) {
	// A short transitory timeout, so the lan entry would expire inside
	// this test without the refresh; the established one is long, so
	// the session itself stays live.
	env->config->timeouts.tcp_transitory = 30;
	env->config->timeouts.tcp_established = 300;

	// A fresh client port, so this test does not disturb the suite's
	// own session.
	const uint16_t port = 2005;
	const uint64_t base = 11000000000000ull;
	const uint64_t sec = 1000000000ull;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	// The client opens the session and the remote's SYN-ACK establishes
	// it.
	dataplane_ut_set_time_ns(env->ut, base);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the SYN must translate");
	struct rte_tcp_hdr *out_tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	const uint16_t allocated = rte_be_to_cpu_16(out_tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN-ACK must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The client stays silent. Well past the transitory timeout the remote
	// is still sending, which is what keeps the session alive.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated, &in), "build failed"
	);
	// A plain ACK from the remote, not the builder's SYN-ACK.
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	dataplane_ut_set_time_ns(env->ut, base + 60 * sec);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped, "return traffic on a live session must not be dropped"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The client speaks again, with a plain ACK rather than a SYN. It
	// must be forwarded: the entry it needs was kept alive by the
	// remote's traffic, and carries the session's external identity.
	dataplane_ut_set_time_ns(env->ut, base + 61 * sec);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"a client returning to a session the remote kept alive must be "
		"forwarded"
	);
	TEST_ASSERT_NOT_NULL(out, "the client's ACK must be translated");
	struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv4_hdr *,
		out->network_header.offset
	);
	TEST_ASSERT_EQUAL(
		ipv4->src_addr,
		pool_addrs[0],
		"the refreshed entry must carry the session's external address"
	);
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->src_port),
		allocated,
		"the refreshed entry must carry the session's external port"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	env->config->timeouts.tcp_transitory = 300;
	env->config->timeouts.tcp_established = 300;
	return TEST_SUCCESS;
}

// The client's address with another final byte: a second client of the
// lan.
static void
nat64s_test_other_client(uint8_t out[16], uint8_t last_byte) {
	memcpy(out, client_addr, 16);
	out[15] = last_byte;
}

// Check that a translated return packet carries the given client as its
// IPv6 destination, port included, and release it.
static int
nat64s_test_assert_reply_to(
	struct packet *out, const uint8_t client6[16], uint16_t client_port
) {
	TEST_ASSERT_NOT_NULL(out, "the reply must be translated");
	TEST_ASSERT(
		out->network_header.type ==
			rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6),
		"the reply must be IPv6"
	);
	struct rte_mbuf *mbuf = packet_to_mbuf(out);
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, client6, 16) == 0,
		"the reply must reach its own client"
	);
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_tcp_hdr *, out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->dst_port),
		client_port,
		"the reply must restore the client's port"
	);
	rte_pktmbuf_free(mbuf);
	return TEST_SUCCESS;
}

// Send one client's echo request through the pipeline and return the
// identifier it left with.
static int
nat64s_test_echo_request(
	struct nat64s_env *env,
	const uint8_t client6[16],
	uint16_t ident,
	uint16_t *translated
) {
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo_from(env, client6, ident, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the echo request must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the echo request must be translated");
	struct rte_icmp_hdr *icmp4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_icmp_hdr *,
		out->transport_header.offset
	);
	*translated = rte_be_to_cpu_16(icmp4->icmp_ident);
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// Check that a translated echo reply carries the given client as its
// IPv6 destination and the client's own identifier, and release it.
static int
nat64s_test_assert_echo_reply_to(
	struct packet *out, const uint8_t client6[16], uint16_t ident
) {
	TEST_ASSERT_NOT_NULL(out, "the echo reply must be translated");
	TEST_ASSERT(
		out->network_header.type ==
			rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6),
		"the echo reply must be IPv6"
	);
	struct rte_mbuf *mbuf = packet_to_mbuf(out);
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, client6, 16) == 0,
		"the echo reply must reach its own client"
	);
	struct yanet_icmp6_hdr *icmp6 = rte_pktmbuf_mtod_offset(
		mbuf, struct yanet_icmp6_hdr *, out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(icmp6->yanet_icmp6_id),
		ident,
		"the echo reply must restore the client's identifier"
	);
	rte_pktmbuf_free(mbuf);
	return TEST_SUCCESS;
}

// Send the remote's echo reply, which carries the identifier the request
// left with, and check which client it reaches.
static int
nat64s_test_echo_answered(
	struct nat64s_env *env,
	uint16_t translated,
	const uint8_t client6[16],
	uint16_t ident
) {
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_echo_reply(env, translated, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the echo reply must not be dropped");
	return nat64s_test_assert_echo_reply_to(out, client6, ident);
}

// An echo identifier outside the port window is translated like a port:
// the request leaves with an in-window identifier, and the reply, which
// carries that one, finds the session and restores the client's own.
static int
test_echo_identifier_outside_window_round_trips(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 20000000000000ull);
	const uint16_t ident = 7;

	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo(env, ident, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the echo request must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the echo request must be translated");
	struct rte_icmp_hdr *icmp4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_icmp_hdr *,
		out->transport_header.offset
	);
	uint16_t translated = rte_be_to_cpu_16(icmp4->icmp_ident);
	TEST_ASSERT(
		translated >= 1024 && translated < 4096,
		"an out-of-window identifier must be translated into the window"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_echo_reply(env, translated, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"the echo reply carrying the translated identifier must find "
		"the "
		"session"
	);
	TEST_ASSERT_NOT_NULL(out, "the echo reply must be translated");
	struct yanet_icmp6_hdr *icmp6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct yanet_icmp6_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		icmp6->icmp6_type,
		129,
		"the reply must become an ICMPv6 echo reply"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(icmp6->yanet_icmp6_id),
		ident,
		"the client's identifier must be restored"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// An error from the remote quoting that request is found through the
	// same session, and the client sees its own identifier in the quote.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_error_quoting_echo(env, translated, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"an error quoting the echo request must not be dropped"
	);
	TEST_ASSERT_NOT_NULL(
		out, "an error quoting the echo request must be translated"
	);
	struct rte_mbuf *mbuf = packet_to_mbuf(out);
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, client_addr, 16) == 0,
		"the error must reach the client"
	);
	struct yanet_icmp6_hdr *quoted = rte_pktmbuf_mtod_offset(
		mbuf,
		struct yanet_icmp6_hdr *,
		out->transport_header.offset + sizeof(struct yanet_icmp6_hdr) +
			sizeof(struct rte_ipv6_hdr)
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(quoted->yanet_icmp6_id),
		ident,
		"the quoted identifier must be the client's own"
	);
	rte_pktmbuf_free(mbuf);

	// A client-side error quoting the inbound echo reply, under the
	// client's own identifier, finds the session as well: the remote
	// sees in the quote the identifier it answered under.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big_quoting_echo(env, ident, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped, "an error quoting the echo reply must not be dropped"
	);
	TEST_ASSERT_NOT_NULL(
		out, "an error quoting the echo reply must be translated"
	);
	mbuf = packet_to_mbuf(out);
	struct rte_icmp_hdr *quoted_reply = rte_pktmbuf_mtod_offset(
		mbuf,
		struct rte_icmp_hdr *,
		out->transport_header.offset + sizeof(struct rte_icmp_hdr) +
			sizeof(struct rte_ipv4_hdr)
	);
	TEST_ASSERT_EQUAL(
		quoted_reply->icmp_type,
		ICMP_ECHOREPLY,
		"the quoted echo reply must leave as an ICMP echo reply"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(quoted_reply->icmp_ident),
		translated,
		"the quoted identifier must be the one the remote answered "
		"under"
	);
	rte_pktmbuf_free(mbuf);
	return TEST_SUCCESS;
}

// Two clients pinging one remote with the same in-window identifier: the
// second is moved to a free identifier on both ports of its session key,
// so the remote's answer, which carries the moved identifier, reaches the
// second client.
static int
test_echo_on_taken_identifier_moves_whole_key(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 20500000000000ull);

	uint8_t first_client[16];
	uint8_t second_client[16];
	nat64s_test_other_client(first_client, 0x61);
	nat64s_test_other_client(second_client, 0x62);

	uint16_t kept = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_request(env, first_client, 2000, &kept),
		"the first client's request failed"
	);
	TEST_ASSERT_EQUAL(kept, 2000, "an in-window identifier must be kept");

	uint16_t moved = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_request(env, second_client, 2000, &moved),
		"the second client's request failed"
	);
	TEST_ASSERT(
		moved >= 1024 && moved < 4096 && moved != 2000,
		"an identifier another client holds towards this remote must "
		"be "
		"moved inside the window"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_answered(env, moved, second_client, 2000),
		"the second client's answer must find the second client"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_answered(env, 2000, first_client, 2000),
		"the first client's answer must still find the first client"
	);
	return TEST_SUCCESS;
}

// A moved echo lands on no identifier another echo holds towards the same
// remote: with identifiers 2100 and 2101 taken, a third client's 2100
// moves to 2102, and every answer reaches its own client. The identifiers are
// not those of the scenario before, whose sessions are still alive.
static int
test_echo_probe_skips_identifiers_others_hold(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 20650000000000ull);

	uint8_t first_client[16];
	uint8_t holder_client[16];
	uint8_t moved_client[16];
	nat64s_test_other_client(first_client, 0x71);
	nat64s_test_other_client(holder_client, 0x72);
	nat64s_test_other_client(moved_client, 0x73);

	uint16_t ident = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_request(env, first_client, 2100, &ident),
		"the first client's request failed"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_request(env, holder_client, 2101, &ident),
		"the holder's request failed"
	);
	TEST_ASSERT_EQUAL(ident, 2101, "an in-window identifier must be kept");

	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_request(env, moved_client, 2100, &ident),
		"the moved client's request failed"
	);
	TEST_ASSERT_EQUAL(
		ident,
		2102,
		"an echo must move past an identifier another echo holds"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_answered(env, 2102, moved_client, 2100),
		"the moved client's answer must find the moved client"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_answered(env, 2101, holder_client, 2101),
		"the holder's answer must find the holder"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_answered(env, 2100, first_client, 2100),
		"the first client's answer must find the first client"
	);
	return TEST_SUCCESS;
}

// An identifier of zero is the client's own like any other.
//
// The request leaves with a translated one, as zero lies outside the
// port window, and the reply comes back under the client's zero.
static int
test_echo_identifier_zero_round_trips(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 20750000000000ull);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_echo(env, 0, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the echo request must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the echo request must be translated");
	struct rte_icmp_hdr *icmp4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_icmp_hdr *,
		out->transport_header.offset
	);
	uint16_t translated = rte_be_to_cpu_16(icmp4->icmp_ident);
	TEST_ASSERT(
		translated != 0,
		"an identifier outside the window must be translated"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	return nat64s_test_echo_answered(env, translated, client_addr, 0);
}

// Of ICMP only echoes cross besides errors.
//
// A message of any other type is dropped before it takes a session: the
// remote's answer to the identifier it carried finds nothing.
static int
test_unsupported_icmp_type_takes_no_session(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 20800000000000ull);
	// An identifier inside the window: the answer carries it unchanged.
	const uint16_t ident = 2106;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo(env, ident, &in), "build failed"
	);
	uint8_t *type = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in), uint8_t *, in->transport_header.offset
	);
	*type = 139; // node information query
	uint64_t refused = nat64s_stat(env, NAT64S_ICMP_UNSUPPORTED);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"an ICMP message that is neither an echo nor an error must be "
		"dropped"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_echo_reply(env, ident, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out, "a message the translation drops must leave no session"
	);
	TEST_ASSERT(
		dropped, "the answer must be dropped for want of a session"
	);
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_ICMP_UNSUPPORTED),
		refused + 1,
		"the dropped message must be counted"
	);

	// The same from the remote: a type the translation does not carry is
	// dropped although it holds the identifier of a live echo session.
	const uint16_t live_ident = 2107;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo(env, live_ident, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the echo request must open its session");
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_echo_reply(env, live_ident, &in), "build failed"
	);
	uint8_t *reply_type = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in), uint8_t *, in->transport_header.offset
	);
	*reply_type = 13; // timestamp request
	refused = nat64s_stat(env, NAT64S_ICMP_UNSUPPORTED);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out,
		"an ICMPv4 message that is neither an echo nor an error must "
		"be dropped"
	);
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_ICMP_UNSUPPORTED),
		refused + 1,
		"the dropped message must be counted"
	);
	return TEST_SUCCESS;
}

// Towards one remote an external tuple belongs to one client: a second
// client arriving with the same in-window source port is moved to a free
// port, and each client's return traffic still reaches its own client.
static int
test_taken_tuple_moves_to_free_port(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 21000000000000ull);

	// The first client keeps its in-window port 2000: that is the tuple
	// the second client derives.
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2000, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the first client's SYN must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));

	uint8_t second_client[16];
	nat64s_test_other_client(second_client, 0x02);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_from(env, second_client, 2000, remote4, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the second client's SYN must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the second client's SYN must be translated");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t moved_port = rte_be_to_cpu_16(tcp->src_port);
	TEST_ASSERT(
		moved_port >= 1024 && moved_port < 4096,
		"the moved port must stay inside the window"
	);
	TEST_ASSERT(
		moved_port != 2000,
		"a port another client holds towards this remote must not be "
		"shared"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, moved_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the second client's reply must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_reply_to(out, second_client, 2000),
		"the second client's reply must reach the second client"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, 2000, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the first client's reply must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_reply_to(out, client_addr, 2000),
		"the first client's reply must still reach the first client"
	);
	return TEST_SUCCESS;
}

// A client moved off a taken port walks the window upwards and past its
// end back to its first port: no port outside the window is ever used.
static int
test_taken_top_port_wraps_to_window_start(struct nat64s_env *env) {
	// Three ports, so the top one has no neighbor inside the window.
	const struct nat64s_env_settings narrow = {
		.port_lo = 2000,
		.port_hi = 2003,
		.timeouts = NAT64S_TEST_TIMEOUTS,
	};
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &narrow), "reconfigure failed"
	);
	dataplane_ut_set_time_ns(env->ut, 21500000000000ull);

	// The first client holds the window's top port.
	uint8_t top_client[16];
	nat64s_test_other_client(top_client, 0x51);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_from(env, top_client, 2002, remote4, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the first client's SYN must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the first client's SYN must be translated");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->src_port),
		2002,
		"an in-window source port must be kept"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The second client derives the same top port and must move: with no
	// port above it inside the window, the search wraps to the start.
	uint8_t second_client[16];
	nat64s_test_other_client(second_client, 0x52);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_from(env, second_client, 2002, remote4, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the second client's SYN must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the second client's SYN must be translated");
	tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->src_port),
		2000,
		"a port moved past the window's end must wrap to its start"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, 2000, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the second client's reply must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_reply_to(out, second_client, 2002),
		"the wrapped port's reply must reach the second client"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, 2002, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the first client's reply must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_reply_to(out, top_client, 2002),
		"the top port's reply must still reach the first client"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// A client whose source port lies outside the window is given a port of
// its parity (RFC6146 3.5.1.1), whichever the hash derives.
//
// Peers that pair two endpoints by the parity of their ports find each
// other's counterpart behind a translator that keeps it. Sixteen clients,
// eight of either parity, each start a session.
static int
test_allocated_port_keeps_source_parity(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 21500000000000ull);

	for (uint16_t source = 5000; source < 5016; source++) {
		uint8_t client[16];
		nat64s_test_other_client(client, (uint8_t)(0x60 + source));
		struct packet *in = NULL;
		struct packet *out = NULL;
		bool dropped = false;
		TEST_ASSERT_SUCCESS(
			nat64s_make_v6_syn_from(
				env, client, source, remote4, &in
			),
			"build failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		TEST_ASSERT(
			!dropped,
			"the SYN from port %u must not be dropped",
			source
		);
		TEST_ASSERT_NOT_NULL(out, "the SYN must be translated");
		struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
			packet_to_mbuf(out),
			struct rte_tcp_hdr *,
			out->transport_header.offset
		);
		uint16_t allocated = rte_be_to_cpu_16(tcp->src_port);
		TEST_ASSERT_EQUAL(
			allocated & 1,
			source & 1,
			"source port %u: allocated %u of the other parity\n",
			source,
			allocated
		);
		rte_pktmbuf_free(packet_to_mbuf(out));
	}
	return TEST_SUCCESS;
}

// A client moved off a taken port probes the ports of its parity first and
// those of the other parity only once they are exhausted
// (RFC6146 3.5.1.1).
//
// Six ports make three of either parity. Seven clients derive the same
// port: the first keeps it, the next two take the other ports of its
// parity in order, the three after them the ports of the other parity in
// order, and the seventh finds every port taken.
static int
test_taken_port_probes_within_source_parity(struct nat64s_env *env) {
	const struct nat64s_env_settings narrow = {
		.port_lo = 2000,
		.port_hi = 2006,
		.timeouts = NAT64S_TEST_TIMEOUTS,
	};
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &narrow), "reconfigure failed"
	);
	dataplane_ut_set_time_ns(env->ut, 22000000000000ull);

	static const uint16_t expected[] = {2002, 2004, 2000, 2001, 2003, 2005};
	for (size_t idx = 0; idx < sizeof(expected) / sizeof(expected[0]);
	     idx++) {
		uint8_t client[16];
		nat64s_test_other_client(client, (uint8_t)(0x71 + idx));
		struct packet *in = NULL;
		struct packet *out = NULL;
		bool dropped = false;
		TEST_ASSERT_SUCCESS(
			nat64s_make_v6_syn_from(
				env, client, 2002, remote4, &in
			),
			"build failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		TEST_ASSERT(!dropped, "the SYN must not be dropped");
		TEST_ASSERT_NOT_NULL(out, "the SYN must be translated");
		struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
			packet_to_mbuf(out),
			struct rte_tcp_hdr *,
			out->transport_header.offset
		);
		TEST_ASSERT_EQUAL(
			rte_be_to_cpu_16(tcp->src_port),
			expected[idx],
			"the ports probed in the order of parity"
		);
		rte_pktmbuf_free(packet_to_mbuf(out));
	}

	uint8_t seventh[16];
	nat64s_test_other_client(seventh, 0x78);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_from(env, seventh, 2002, remote4, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(dropped, "a client finding every port taken gives up");
	TEST_ASSERT_NULL(out, "nothing is translated for it");

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// A window of one port holds no port of the other parity: a client of
// that parity takes the one port there is
//
// RFC6146 3.5.1.1 keeps the parity while the window has a port of it. The
// top port of a 16-bit field makes a window whose end is one past what
// the field carries; the port is still found.
static int
test_one_port_window_serves_the_parity_it_lacks(struct nat64s_env *env) {
	const struct nat64s_env_settings top = {
		.port_lo = 65535,
		.port_hi = 65536,
		.timeouts = NAT64S_TEST_TIMEOUTS,
	};
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &top), "reconfigure failed"
	);
	dataplane_ut_set_time_ns(env->ut, 27500000000000ull);

	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 5000, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the SYN must be translated");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->src_port),
		65535,
		"an even source port takes the one port of the window, the odd "
		"one"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// A second client of the even parity finds the port taken towards
	// the remote and gives up: the window has nothing else to offer.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_from(env, client_addr, 5002, remote4, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(out, "nothing is translated for the second client");

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// The default window ends with the last port a 16-bit field carries.
//
// A client already using port 65535 keeps it, and a second client moved
// off that port wraps to the window's first port of its parity, 1025.
static int
test_default_window_ends_with_last_port(struct nat64s_env *env) {
	// A window left unset selects the default one.
	const struct nat64s_env_settings full = {
		.timeouts = NAT64S_TEST_TIMEOUTS,
	};
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &full), "reconfigure failed"
	);
	dataplane_ut_set_time_ns(env->ut, 21600000000000ull);

	// The last port lies inside the window: the client keeps it.
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, 65535, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN from port 65535 must not be dropped");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->src_port),
		65535,
		"the last port lies inside the default window and must be kept"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// A second client arriving with the same port, the window's top
	// one, must move: with no port of its parity above it inside the
	// window, the search wraps to the first one of that parity. That
	// port is free towards the remote here: the only live sessions
	// hold 2000 and 2002.
	uint8_t second_client[16];
	nat64s_test_other_client(second_client, 0x52);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_from(
			env, second_client, 65535, remote4, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the second client's SYN must not be dropped");
	tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->src_port),
		1025,
		"a client moved off the last port must wrap to the first one "
		"of its parity"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Each answer reaches its own client.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, 1025, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the wrapped port's reply must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_reply_to(out, second_client, 65535),
		"the wrapped port's reply must reach the second client"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, 65535, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the first client's reply must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_reply_to(out, client_addr, 65535),
		"the last port's reply must still reach the first client"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// An IPv6 MTU limit above the largest one the translation carries is
// held down to it.
//
// The limit reaches the config as the largest carried value, so a direct
// caller cannot hand the translation an arithmetic it does not hold.
static int
test_ipv6_mtu_above_carried_is_held_down(struct nat64s_env *env) {
	const struct nat64s_env_settings large = {
		.port_lo = 1024,
		.port_hi = 4096,
		.timeouts = NAT64S_TEST_TIMEOUTS,
		.mtu_ipv6 = 40000,
	};
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &large), "reconfigure failed"
	);
	TEST_ASSERT_EQUAL(
		env->config->mtu.ipv6,
		NAT64S_MTU_IPV6_MAX,
		"an IPv6 MTU limit above the carried one must be held down"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// An ICMPv6 error whose source lies under a NAT64 prefix would loop
// were it translated (RFC 6146 5.4): it is dropped before the session
// its quote would match is ever looked up.
static int
test_looped_error_dropped(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 22000000000000ull);

	// The quoted session must be alive at this test's timestamp for the
	// drop to be the hairpin rule's doing rather than a missed session.
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, CLIENT_PORT, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the session refresh SYN must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big(env, CLIENT_PORT, &in),
		"build failed"
	);
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct rte_ipv6_hdr *,
		in->network_header.offset
	);
	memcpy(ipv6->src_addr, nat64_prefix, 12);
	memcpy(&ipv6->src_addr[12], remote4, 4);

	uint64_t hairpin_before = nat64s_stat(env, NAT64S_HAIRPIN_LOOP);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"an error sourced from under a NAT64 prefix must be dropped"
	);
	TEST_ASSERT_NULL(out, "a looping error must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_HAIRPIN_LOOP),
		hairpin_before + 1,
		"the loop counter must count the error"
	);
	return TEST_SUCCESS;
}

// A client-side error whose quote carries a Hop-by-Hop header ahead of
// the TCP header is refused, whatever session it names: the translation
// would drop the header and still size the quote as though it had
// stayed. The error counts as one the translation cannot carry.
static int
test_client_error_quoting_options_refused(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 22200000000000ull);
	TEST_ASSERT_SUCCESS(nat64s_test_warm_session(env), "warm-up failed");

	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big_with_options(
			env, CLIENT_PORT, &in
		),
		"build failed"
	);
	uint64_t unsupported = nat64s_stat(env, NAT64S_ICMP_UNSUPPORTED);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"an error quoting a packet with extension headers must be "
		"dropped"
	);
	TEST_ASSERT_NULL(out, "the error must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_ICMP_UNSUPPORTED),
		unsupported + 1,
		"the error must be counted as one the translation cannot carry"
	);
	return TEST_SUCCESS;
}

// The remote's error whose quote carries options in its IPv4 header is
// refused, and counts as one the translation cannot carry: translated,
// the options would be counted in the translated quote's length. A
// quote whose IPv4 header is cut short of its own size is malformed
// instead.
static int
test_remote_error_quoting_ip_options_refused(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 22300000000000ull);
	TEST_ASSERT_SUCCESS(nat64s_test_warm_session(env), "warm-up failed");

	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed_with_ip_options(
			env, env->allocated_port, &in
		),
		"build failed"
	);
	uint64_t unsupported = nat64s_stat(env, NAT64S_ICMP_UNSUPPORTED);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"an error quoting a packet with IPv4 options must be dropped"
	);
	TEST_ASSERT_NULL(out, "the error must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_ICMP_UNSUPPORTED),
		unsupported + 1,
		"the error must be counted as one the translation cannot carry"
	);

	// A quote whose IPv4 header is cut short of its own size is
	// malformed, not one the translation cannot carry.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, env->allocated_port, &in),
		"build failed"
	);
	struct rte_ipv4_hdr *cut_short = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct rte_ipv4_hdr *,
		in->transport_header.offset + sizeof(struct rte_icmp_hdr)
	);
	cut_short->version_ihl = RTE_IPV4_VHL_DEF - 1;
	uint64_t malformed = nat64s_stat(env, NAT64S_MALFORMED);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"an error quoting a cut-short IPv4 header must be dropped"
	);
	TEST_ASSERT_NULL(out, "the error must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_MALFORMED),
		malformed + 1,
		"the error must be counted as malformed"
	);
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_ICMP_UNSUPPORTED),
		unsupported + 1,
		"a malformed quote is not one the translation cannot carry"
	);
	return TEST_SUCCESS;
}

// An error is translated only when it is addressed to the sender of the
// packet it quotes: one addressed anywhere else is dropped, whatever
// session its quote names.
static int
test_error_addressed_elsewhere_dropped(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 22400000000000ull);
	TEST_ASSERT_SUCCESS(nat64s_test_warm_session(env), "warm-up failed");

	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	size_t dst_off = offsetof(struct rte_ipv6_hdr, dst_addr);

	// A client-side error addressed outside every configured prefix.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big(env, CLIENT_PORT, &in),
		"build failed"
	);
	memcpy(rte_pktmbuf_mtod_offset(
		       packet_to_mbuf(in),
		       uint8_t *,
		       in->network_header.offset + dst_off
	       ),
	       client_addr,
	       16);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"an error addressed outside the prefixes must be dropped"
	);

	// A client-side error addressed to another remote under the prefix.
	const uint8_t other_remote[4] = {192, 0, 2, 35};
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big(env, CLIENT_PORT, &in),
		"build failed"
	);
	memcpy(rte_pktmbuf_mtod_offset(
		       packet_to_mbuf(in),
		       uint8_t *,
		       in->network_header.offset + dst_off + 12
	       ),
	       other_remote,
	       4);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped, "an error addressed to another remote must be dropped"
	);

	// A remote's error addressed to another address of the pool.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, env->allocated_port, &in),
		"build failed"
	);
	struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct rte_ipv4_hdr *,
		in->network_header.offset
	);
	ipv4->dst_addr = other_pool_addr;
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"an error addressed to another pool address must be dropped"
	);

	// The same remote's error, addressed to the session's public
	// address, is translated.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, env->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"the error addressed to the session must be translated"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// A SYN whose first segment ends inside its TCP header, the rest riding
// in a second segment, is dropped and leaves no session behind. The flag
// byte the module must not read sits in the head segment's tailroom, here
// deliberately holding a SYN.
static int
test_truncated_syn_leaves_no_session(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 23000000000000ull);
	const uint16_t port = 2012;

	struct packet *in = NULL;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	// The TCP header past its two ports moves into the second segment.
	TEST_ASSERT_SUCCESS(
		nat64s_test_split_tcp_header(env, in, 4), "split failed"
	);

	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"a SYN whose flags lie outside the first segment must be "
		"dropped"
	);
	TEST_ASSERT_NULL(out, "a SYN cut inside its header must not translate");

	// No session survived it: the flow's next packet, a plain ACK, has
	// nothing to find and is refused like any TCP packet that did not
	// open with a SYN.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"a session must not survive a SYN whose flags could not be read"
	);
	return TEST_SUCCESS;
}

// A transport header that continues past the first segment is refused
// even when both its ports sit in it and no port is to be rewritten.
//
// The translation rewrites the header's checksum where it expects the
// header, in the first segment: such a packet of a live session would go
// out with the checksum written beside the header, in either direction.
static int
test_split_transport_header_refused(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 23200000000000ull);
	// A port inside the window stays the session's own.
	const uint16_t port = 2108;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));
	uint64_t malformed = nat64s_stat(env, NAT64S_MALFORMED);

	// The client's ACK.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(
		nat64s_test_split_tcp_header(env, in, 4), "split failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out, "a client packet whose header is split must not translate"
	);
	TEST_ASSERT(
		dropped, "a client packet whose header is split must be dropped"
	);

	// The remote's ACK, answered under the port the client kept.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port, &in), "build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(
		nat64s_test_split_tcp_header(env, in, 4), "split failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out, "a return packet whose header is split must not translate"
	);
	TEST_ASSERT(
		dropped, "a return packet whose header is split must be dropped"
	);
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_MALFORMED),
		malformed + 2,
		"the refused packets must be counted"
	);

	// Whole packets of the session still translate.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the session must survive the refused packets");
	rte_pktmbuf_free(packet_to_mbuf(out));
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the client's whole packet must still translate");
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// The first fragment of a datagram is refused like the later ones.
//
// It carries the transport header a session would key on, but no session
// can serve the fragments that follow it: none is taken for it.
static int
test_first_fragment_refused(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 23400000000000ull);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2109, &in), "build failed");
	// The parser's mark of a fragmented datagram, on a fragment whose
	// offset is zero.
	in->flags |= 1 << PACKET_FLAG_FRAGMENTED;
	TEST_ASSERT_EQUAL(
		in->fragment_offset, 0, "the first fragment's offset is zero"
	);

	uint64_t refused = nat64s_stat(env, NAT64S_FRAGMENTED);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(out, "the first fragment must not translate");
	TEST_ASSERT(dropped, "the first fragment must be dropped");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_FRAGMENTED),
		refused + 1,
		"the refused fragment must be counted"
	);

	// Nothing was recorded for it: the datagram's whole SYN still opens
	// the session.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2109, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the whole SYN must still open its session");
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// A new session keeps the port its own wan entry already holds.
//
// The wan entry is written before the lan entry, and another worker may
// handle the same first packet: in both cases the session meets its own
// entry at the port it derived, and stays on that one port.
static int
test_own_wan_entry_keeps_its_port(struct nat64s_env *env) {
	const uint64_t now = 23600000000000ull;
	dataplane_ut_set_time_ns(env->ut, now);
	// A port inside the window is the session's on both sides.
	const uint16_t port = 2110;

	// The wan entry on its own, as a first packet whose lan insert
	// found no room leaves it.
	struct nat64state_wan_key wan_key = nat64s_test_wan_key(port);
	struct nat64state_value entry = {0};
	entry.cli_port = port;
	memcpy(entry.src6, client_addr, sizeof(entry.src6));
	memcpy(entry.prefix, nat64_prefix, sizeof(entry.prefix));
	fwtable_t *wan_table =
		fwstate_map_nat64_object_wan_table(&env->map->cp_object);
	rwlock_t *lock = NULL;
	TEST_ASSERT(
		fwtable_insert(
			wan_table,
			0,
			now,
			300ull * 1000000000ull,
			&wan_key,
			&entry,
			&lock
		) >= 0,
		"the session's wan entry must be recorded"
	);
	rwlock_write_unlock(lock);
	// The probe is to meet it.
	void *found = NULL;
	lock = NULL;
	bool from_stale = false;
	TEST_ASSERT(
		fwtable_lookup(
			wan_table, now, &wan_key, &found, &lock, &from_stale
		) >= 0,
		"the recorded wan entry must be found"
	);
	if (lock != NULL) {
		rwlock_read_unlock(lock);
	}

	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->src_port),
		port,
		"the session must keep the port its own wan entry holds"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The lan entry was written as well: the client's next packet finds
	// the session.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"the client's next packet must find the session it completed"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// And the remote's answer to the kept port reaches the client.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the answer to the kept port must be translated");
	return nat64s_test_assert_reply_to(out, client_addr, port);
}

// One client endpoint under two configured prefixes derives one external
// tuple towards one remote.
//
// The session under the second prefix moves off the first one's port
// while that lives, and each answer returns under its own session's
// prefix.
static int
test_second_prefix_moves_off_live_session(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 23700000000000ull);
	// A port inside the window is kept, so both sessions derive it.
	const uint16_t port = 2111;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN under the first prefix must translate");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->src_port),
		port,
		"the first session must keep its in-window port"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The same client endpoint towards the same remote.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to2(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN under the second prefix must translate");
	tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t moved = rte_be_to_cpu_16(tcp->src_port);
	TEST_ASSERT(
		moved != port,
		"the second session must move off the first one's port"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Each answer returns under its own session's prefix.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the first session's answer must be translated");
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv6_hdr *,
		out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->src_addr, prefixes[0], NAT64S_PREFIX_LEN) == 0,
		"the first session's answer must return under the first prefix"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, moved, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the second session's answer must be translated");
	ipv6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv6_hdr *,
		out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->src_addr, prefixes[1], NAT64S_PREFIX_LEN) == 0,
		"the second session's answer must return under the second "
		"prefix"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// Add bytes to a ones-complement sum, as sixteen-bit words in network
// order, a last odd byte standing in the high one of a word.
static uint32_t
nat64s_test_sum_bytes(uint32_t sum, const uint8_t *bytes, size_t len) {
	for (size_t i = 0; i + 1 < len; i += 2) {
		sum += ((uint32_t)bytes[i] << 8) | bytes[i + 1];
	}
	if (len & 1) {
		sum += (uint32_t)bytes[len - 1] << 8;
	}
	return sum;
}

// Fold a ones-complement sum to the checksum a sender stores: all ones
// where the complement comes out as zero.
static uint16_t
nat64s_test_fold(uint32_t sum) {
	while (sum >> 16) {
		sum = (sum & 0xffff) + (sum >> 16);
	}
	return sum == 0xffff ? 0xffff : (uint16_t)(~sum & 0xffff);
}

// The checksum a sender stores in a UDP datagram, a TCP segment or an
// ICMPv6 message of the given bytes over the pseudo-header of IPv6, the
// message given with its checksum field zero.
static uint16_t
nat64s_test_checksum_v6(
	const uint8_t src[16],
	const uint8_t dst[16],
	uint8_t proto,
	const uint8_t *message,
	size_t len
) {
	uint8_t length[4] = {
		0,
		0,
		(uint8_t)(len >> 8),
		(uint8_t)len,
	};
	uint32_t sum = nat64s_test_sum_bytes(0, src, 16);
	sum = nat64s_test_sum_bytes(sum, dst, 16);
	sum = nat64s_test_sum_bytes(sum, length, sizeof(length));
	return nat64s_test_fold(
		sum + proto + nat64s_test_sum_bytes(0, message, len)
	);
}

// The checksum a sender stores in an ICMPv4 message over its bytes alone,
// which have no pseudo-header behind them.
static uint16_t
nat64s_test_checksum_icmp4(const uint8_t *message, size_t len) {
	return nat64s_test_fold(nat64s_test_sum_bytes(0, message, len));
}

// The checksum over the pseudo-header of IPv4, the addresses in network
// order.
static uint16_t
nat64s_test_checksum_v4(
	uint32_t src,
	uint32_t dst,
	uint8_t proto,
	const uint8_t *message,
	size_t len
) {
	uint8_t words[12];
	memcpy(words, &src, 4);
	memcpy(words + 4, &dst, 4);
	words[8] = 0;
	words[9] = proto;
	words[10] = (uint8_t)(len >> 8);
	words[11] = (uint8_t)len;
	return nat64s_test_fold(
		nat64s_test_sum_bytes(0, words, sizeof(words)) +
		nat64s_test_sum_bytes(0, message, len)
	);
}

// Build a parsed packet of the bytes behind an Ethernet header of the type.
static int
nat64s_make_frame(
	struct nat64s_env *env,
	const uint8_t *bytes,
	size_t len,
	uint16_t ether_type,
	struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");
	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf, sizeof(struct rte_ether_hdr) + len
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));
	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(ether_type);
	memcpy(ether + 1, bytes, len);
	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// The transport checksums an ICMP error quotes follow the rewrite of the
// tuple, in either direction.
//
// An error quoting a packet of the session shows the receiver the tuple its
// own side saw: the client its address and port, the remote the public
// ones. The checksum of the quoted transport header is repaired for the
// rewrite, so the quote carries the checksum the receiver's peer computed
// over the packet as it sent it, carried across the families by the shared
// core. A UDP datagram, a TCP segment and an echo are quoted with checksums
// computed as their senders do, from the remote's error to the client and
// from the client's to the remote.
static int
test_quoted_checksum_follows_the_tuple_rewrite(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 27300000000000ull);
	static const uint8_t payload[16] = {
		0x30,
		0x31,
		0x32,
		0x33,
		0x34,
		0x35,
		0x36,
		0x37,
		0x38,
		0x39,
		0x3a,
		0x3b,
		0x3c,
		0x3d,
		0x3e,
		0x3f,
	};
	const uint8_t protos[] = {IPPROTO_UDP, IPPROTO_TCP, IPPROTO_ICMPV6};
	const char *const names[] = {"udp", "tcp", "echo"};
	uint8_t remote6[16];
	memcpy(remote6, nat64_prefix, NAT64S_PREFIX_LEN);
	memcpy(remote6 + NAT64S_PREFIX_LEN, &remote_addr, 4);
	// The ports of the outbound packet as the remote sees it: the
	// allocated one and its own.
	for (size_t p = 0; p < sizeof(protos) / sizeof(protos[0]); p++) {
		uint8_t proto = protos[p];
		bool echo = proto == IPPROTO_ICMPV6;
		size_t header =
			proto == IPPROTO_TCP   ? sizeof(struct rte_tcp_hdr)
			: proto == IPPROTO_UDP ? sizeof(struct rte_udp_hdr)
					       : sizeof(struct rte_icmp_hdr);
		// Where the checksum of the message lies in its header, and
		// the fields a port rewrite touches: the source and the
		// destination port, the identifier of an echo.
		size_t cksum_off =
			proto == IPPROTO_TCP
				? offsetof(struct rte_tcp_hdr, cksum)
			: proto == IPPROTO_UDP
				? offsetof(struct rte_udp_hdr, dgram_cksum)
				: offsetof(struct rte_icmp_hdr, icmp_cksum);
		size_t len = header + sizeof(payload);
		uint8_t message[64];
		memset(message, 0, len);
		size_t sport_off = 0, dport_off = 2;
		if (echo) {
			sport_off = dport_off =
				offsetof(struct rte_icmp_hdr, icmp_ident);
		}
		memcpy(message + header, payload, sizeof(payload));

		// The session: the client's packet leaves under the allocated
		// port.
		struct packet *in = NULL;
		struct packet *out = NULL;
		bool dropped = false;
		if (proto == IPPROTO_TCP) {
			TEST_ASSERT_SUCCESS(
				nat64s_make_v6_syn(env, CLIENT_PORT, &in),
				"build failed"
			);
		} else {
			TEST_ASSERT_SUCCESS(
				nat64s_make_v6_datagram(
					env,
					client_addr,
					CLIENT_PORT,
					remote4,
					REMOTE_PORT,
					false,
					&in
				),
				"build failed"
			);
			if (echo) {
				rte_pktmbuf_free(packet_to_mbuf(in));
				TEST_ASSERT_SUCCESS(
					nat64s_make_v6_echo(
						env, CLIENT_PORT, &in
					),
					"build failed"
				);
			}
		}
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped),
			"%s: run failed",
			names[p]
		);
		TEST_ASSERT(
			!dropped, "%s: the packet must translate", names[p]
		);
		TEST_ASSERT_NOT_NULL(
			out, "%s: the packet must translate", names[p]
		);
		// An echo quotes its identifier where a datagram or a segment
		// quotes its source port: the first field of the quoted header
		// either way, read through the header's own type.
		struct rte_mbuf *quoted = packet_to_mbuf(out);
		uint16_t allocated;
		if (echo) {
			struct rte_icmp_hdr *header = rte_pktmbuf_mtod_offset(
				quoted,
				struct rte_icmp_hdr *,
				out->transport_header.offset
			);
			allocated = rte_be_to_cpu_16(header->icmp_ident);
		} else {
			allocated = rte_be_to_cpu_16(*rte_pktmbuf_mtod_offset(
				quoted,
				rte_be16_t *,
				out->transport_header.offset
			));
		}
		rte_pktmbuf_free(quoted);
		TEST_ASSERT(
			allocated != CLIENT_PORT,
			"%s: the port is translated",
			names[p]
		);

		// The message the remote sent to the client, as the client
		// received it: from the remote to the allocated port. The
		// echo's identifier stands as both ports.
		uint8_t sent[64];
		memcpy(sent, message, len);
		uint16_t sent_sport = REMOTE_PORT, sent_dport = allocated;
		if (echo) {
			sent_sport = sent_dport = allocated;
			sent[0] = 0; // an echo reply of ICMPv4
		} else if (proto == IPPROTO_UDP) {
			((struct rte_udp_hdr *)sent)->dgram_len =
				rte_cpu_to_be_16(len);
		} else {
			((struct rte_tcp_hdr *)sent)->data_off = 5 << 4;
		}
		*(rte_be16_t *)(sent + sport_off) =
			rte_cpu_to_be_16(sent_sport);
		*(rte_be16_t *)(sent + dport_off) =
			rte_cpu_to_be_16(sent_dport);
		uint16_t sent_checksum =
			echo ? nat64s_test_checksum_icmp4(sent, len)
			     : nat64s_test_checksum_v4(
				       remote_addr,
				       pool_addrs[0],
				       proto,
				       sent,
				       len
			       );
		*(rte_be16_t *)(sent + cksum_off) =
			rte_cpu_to_be_16(sent_checksum);
		// The same message as the client received it over IPv6.
		uint8_t received[64];
		memcpy(received, sent, len);
		*(rte_be16_t *)(received + cksum_off) = 0;
		if (echo) {
			received[0] = 129; // an echo reply of ICMPv6
			*(rte_be16_t *)(received + sport_off) =
				rte_cpu_to_be_16(CLIENT_PORT);
		} else {
			*(rte_be16_t *)(received + dport_off) =
				rte_cpu_to_be_16(CLIENT_PORT);
		}
		*(rte_be16_t *)(received + cksum_off) =
			rte_cpu_to_be_16(nat64s_test_checksum_v6(
				remote6, client_addr, proto, received, len
			));

		// The client's error quoting that packet goes to the remote,
		// which must see its own checksum in the quote.
		uint8_t quote6[40 + 64];
		struct rte_ipv6_hdr *q6 = (struct rte_ipv6_hdr *)quote6;
		memset(q6, 0, sizeof(*q6));
		q6->vtc_flow = rte_cpu_to_be_32(0x60000000);
		q6->payload_len = rte_cpu_to_be_16(len);
		q6->proto = proto;
		memcpy(q6->src_addr, remote6, 16);
		memcpy(q6->dst_addr, client_addr, 16);
		memcpy(quote6 + 40, received, len);
		uint8_t error6[40 + 8 + 40 + 64];
		struct rte_ipv6_hdr *e6 = (struct rte_ipv6_hdr *)error6;
		memset(e6, 0, sizeof(*e6));
		e6->vtc_flow = rte_cpu_to_be_32(0x60000000);
		e6->payload_len = rte_cpu_to_be_16(8 + 40 + len);
		e6->proto = IPPROTO_ICMPV6;
		memcpy(e6->src_addr, client_addr, 16);
		memcpy(e6->dst_addr, remote6, 16);
		error6[40] = 1; // destination unreachable
		error6[41] = 4; // port unreachable
		memcpy(error6 + 48, quote6, 40 + len);
		TEST_ASSERT_SUCCESS(
			nat64s_make_frame(
				env,
				error6,
				48 + 40 + len,
				RTE_ETHER_TYPE_IPV6,
				&in
			),
			"build failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		TEST_ASSERT(
			!dropped,
			"%s: the client's error must translate",
			names[p]
		);
		TEST_ASSERT_NOT_NULL(
			out, "%s: the client's error must translate", names[p]
		);
		uint16_t to_remote = rte_be_to_cpu_16(
			*(rte_be16_t *)((uint8_t *)rte_pktmbuf_mtod_offset(
						packet_to_mbuf(out),
						void *,
						out->transport_header.offset
					) +
					8 + sizeof(struct rte_ipv4_hdr) +
					cksum_off)
		);
		rte_pktmbuf_free(packet_to_mbuf(out));
		TEST_ASSERT_EQUAL(
			to_remote,
			sent_checksum,
			"%s: the quote the remote sees carries its own "
			"checksum",
			names[p]
		);

		// The remote's error quoting the client's packet as the remote
		// saw it goes to the client, which must see its own checksum.
		uint8_t client_sent[64];
		memcpy(client_sent, message, len);
		if (echo) {
			client_sent[0] = 8; // echo request
			*(rte_be16_t *)(client_sent + sport_off) =
				rte_cpu_to_be_16(allocated);
		} else {
			*(rte_be16_t *)(client_sent + sport_off) =
				rte_cpu_to_be_16(allocated);
			*(rte_be16_t *)(client_sent + dport_off) =
				rte_cpu_to_be_16(REMOTE_PORT);
			if (proto == IPPROTO_UDP) {
				((struct rte_udp_hdr *)client_sent)->dgram_len =
					rte_cpu_to_be_16(len);
			} else {
				((struct rte_tcp_hdr *)client_sent)->data_off =
					5 << 4;
			}
		}
		*(rte_be16_t *)(client_sent + cksum_off) = rte_cpu_to_be_16(
			echo ? nat64s_test_checksum_icmp4(client_sent, len)
			     : nat64s_test_checksum_v4(
				       pool_addrs[0],
				       remote_addr,
				       proto,
				       client_sent,
				       len
			       )
		);
		// The client's own packet, its checksum over IPv6.
		uint8_t client_own[64];
		memcpy(client_own, client_sent, len);
		*(rte_be16_t *)(client_own + cksum_off) = 0;
		if (echo) {
			client_own[0] = 128;
			*(rte_be16_t *)(client_own + sport_off) =
				rte_cpu_to_be_16(CLIENT_PORT);
		} else {
			*(rte_be16_t *)(client_own + sport_off) =
				rte_cpu_to_be_16(CLIENT_PORT);
		}
		uint16_t own_checksum = nat64s_test_checksum_v6(
			client_addr, remote6, proto, client_own, len
		);
		*(rte_be16_t *)(client_own + cksum_off) =
			rte_cpu_to_be_16(own_checksum);

		uint8_t quote4[20 + 64];
		struct rte_ipv4_hdr *q4 = (struct rte_ipv4_hdr *)quote4;
		memset(q4, 0, sizeof(*q4));
		q4->version_ihl = RTE_IPV4_VHL_DEF;
		q4->total_length = rte_cpu_to_be_16(20 + len);
		q4->next_proto_id = echo ? IPPROTO_ICMP : proto;
		q4->src_addr = pool_addrs[0];
		q4->dst_addr = remote_addr;
		memcpy(quote4 + 20, client_sent, len);
		uint8_t error4[20 + 8 + 20 + 64];
		struct rte_ipv4_hdr *e4 = (struct rte_ipv4_hdr *)error4;
		memset(e4, 0, sizeof(*e4));
		e4->version_ihl = RTE_IPV4_VHL_DEF;
		e4->total_length = rte_cpu_to_be_16(20 + 8 + 20 + len);
		e4->time_to_live = 64;
		e4->next_proto_id = IPPROTO_ICMP;
		e4->src_addr = remote_addr;
		e4->dst_addr = pool_addrs[0];
		e4->hdr_checksum = rte_ipv4_cksum(e4);
		error4[20] = 3; // destination unreachable
		error4[21] = 3; // port unreachable
		memcpy(error4 + 28, quote4, 20 + len);
		TEST_ASSERT_SUCCESS(
			nat64s_make_frame(
				env,
				error4,
				28 + 20 + len,
				RTE_ETHER_TYPE_IPV4,
				&in
			),
			"build failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		TEST_ASSERT(
			!dropped,
			"%s: the remote's error must translate",
			names[p]
		);
		TEST_ASSERT_NOT_NULL(
			out, "%s: the remote's error must translate", names[p]
		);
		uint16_t to_client = rte_be_to_cpu_16(
			*(rte_be16_t *)((uint8_t *)rte_pktmbuf_mtod_offset(
						packet_to_mbuf(out),
						void *,
						out->transport_header.offset
					) +
					8 + sizeof(struct rte_ipv6_hdr) +
					cksum_off)
		);
		rte_pktmbuf_free(packet_to_mbuf(out));
		TEST_ASSERT_EQUAL(
			to_client,
			own_checksum,
			"%s: the quote the client sees carries its own "
			"checksum",
			names[p]
		);
	}
	return TEST_SUCCESS;
}

// Two source ports of one client, of one parity, whose derived external
// ports coincide.
//
// The second flow finds the first one's entry under the port it derived.
// The entry is another client port's, so the flow moves, and each answer
// reaches its own client port.
static int
test_derived_port_collision_between_client_ports_moves(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 23800000000000ull);
	const uint16_t first_port = 127;
	const uint16_t second_port = 4111;
	const uint8_t other_remote[4] = {192, 0, 2, 99};
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, first_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the first flow's SYN must translate");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t derived = rte_be_to_cpu_16(tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The precondition, read off the second flow towards another remote:
	// both client ports derive one external port.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to(env, second_port, other_remote, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"the second flow's SYN towards another remote must "
		"translate"
	);
	tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(tcp->src_port),
		derived,
		"the two client ports must derive one external port"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Towards the first flow's remote, the derived port is that flow's.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, second_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the second flow's SYN must translate");
	tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t moved = rte_be_to_cpu_16(tcp->src_port);
	TEST_ASSERT(
		moved != derived,
		"the second flow must move off the first one's derived port"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Each answer reaches its own client port.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, derived, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the first flow's answer must be translated");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_reply_to(out, client_addr, first_port),
		"the first flow's answer must reach its own client port"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, moved, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the second flow's answer must be translated");
	return nat64s_test_assert_reply_to(out, client_addr, second_port);
}

// A packet the translation refuses takes no session and refreshes none.
//
// The translation refuses a Routing header of the deprecated type 0
// itself; one of another type it carries. A SYN with the refused header
// is dropped like any other refused packet, and nothing is recorded for
// it: the flow's next packet finds no session. A refused packet of a
// session that exists refreshes nothing either.
static int
test_refused_translation_takes_no_session(struct nat64s_env *env) {
	const uint64_t sec = 1000000000ull;
	const uint64_t now = 23900000000000ull;
	dataplane_ut_set_time_ns(env->ut, now);
	const uint16_t port = 2115;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_with_routing(env, port, 0, &in),
		"build failed"
	);
	TEST_ASSERT_EQUAL(
		in->transport_header.type,
		IPPROTO_TCP,
		"the TCP header must be found past the routing header"
	);
	uint64_t translated = nat64s_stat(env, NAT64S_TRANSLATED_V6_TO_V4);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out, "a SYN the translation refuses must not be forwarded"
	);
	TEST_ASSERT(dropped, "a SYN the translation refuses must be dropped");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_TRANSLATED_V6_TO_V4),
		translated,
		"a refused packet is no translation"
	);

	// Nothing was recorded for it: the flow's next packet, a plain ACK,
	// has nothing to find and is refused like any TCP packet that did
	// not open with a SYN.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out,
		"a session must not survive a packet the translation refused"
	);
	TEST_ASSERT(dropped, "the ACK must be dropped for want of a session");

	// The control: the same SYN with a Routing header of another type is
	// carried, so the drop above was the type's.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_with_routing(env, port, 2, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"a SYN with a Routing header of another type must be carried"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// A refused packet of an existing session does not keep it alive:
	// past the transitory timeout without a translatable packet, the
	// session is gone.
	const uint16_t live_port = 2116;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, live_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the live flow's SYN must open its session");
	rte_pktmbuf_free(packet_to_mbuf(out));

	dataplane_ut_set_time_ns(env->ut, now + 250 * sec);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_with_routing(env, live_port, 0, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(
		out, "a refused packet of a live session must not be forwarded"
	);

	dataplane_ut_set_time_ns(env->ut, now + 400 * sec);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, live_port, &in), "build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_NULL(out, "a refused packet must not keep a session alive");
	TEST_ASSERT(dropped, "the session must have aged out unrefreshed");
	return TEST_SUCCESS;
}

// A new flow finding every candidate port taken towards its remote gives
// up instead of sharing one: its SYN is dropped, and the sessions holding
// the ports keep answering their own clients.
static int
test_exhausted_window_drops_new_flow(struct nat64s_env *env) {
	// Four ports, so four clients fill the window completely.
	const struct nat64s_env_settings narrow = {
		.port_lo = 2000,
		.port_hi = 2004,
		.timeouts = NAT64S_TEST_TIMEOUTS,
	};
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &narrow), "reconfigure failed"
	);
	dataplane_ut_set_time_ns(env->ut, 24000000000000ull);

	// Each client's in-window source port is kept, so the four of them
	// hold the whole window towards the test remote.
	uint16_t held[4];
	for (size_t idx = 0; idx < 4; ++idx) {
		uint8_t client6[16];
		nat64s_test_other_client(client6, (uint8_t)(0x21 + idx));
		const uint16_t client_port = (uint16_t)(2000 + idx);

		struct packet *in = NULL;
		struct packet *out = NULL;
		bool dropped = false;
		TEST_ASSERT_SUCCESS(
			nat64s_make_v6_syn_from(
				env, client6, client_port, remote4, &in
			),
			"build failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		TEST_ASSERT(
			!dropped, "an in-window client must not be dropped"
		);
		TEST_ASSERT_NOT_NULL(
			out, "an in-window client must be translated"
		);
		struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
			packet_to_mbuf(out),
			struct rte_tcp_hdr *,
			out->transport_header.offset
		);
		held[idx] = rte_be_to_cpu_16(tcp->src_port);
		TEST_ASSERT_EQUAL(
			held[idx],
			client_port,
			"an in-window source port must be kept"
		);
		rte_pktmbuf_free(packet_to_mbuf(out));
	}

	// A fifth client derives one of the four ports as well: all of them
	// are taken.
	uint8_t fifth_client[16];
	nat64s_test_other_client(fifth_client, 0x31);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_from(env, fifth_client, 3000, remote4, &in),
		"build failed"
	);
	uint64_t failed_before = nat64s_stat(env, NAT64S_INSERT_FAILED);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"a flow with no free port towards its remote must be dropped"
	);
	TEST_ASSERT_NULL(out, "an unplaceable flow must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_INSERT_FAILED),
		failed_before + 1,
		"the insert-failed counter must count the unplaceable flow"
	);

	for (size_t idx = 0; idx < 4; ++idx) {
		uint8_t client6[16];
		nat64s_test_other_client(client6, (uint8_t)(0x21 + idx));

		TEST_ASSERT_SUCCESS(
			nat64s_make_v4_reply(env, held[idx], &in),
			"build failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		TEST_ASSERT(!dropped, "a held port must keep answering");
		TEST_ASSERT_SUCCESS(
			nat64s_test_assert_reply_to(
				out, client6, (uint16_t)(2000 + idx)
			),
			"a held port must keep answering its own client"
		);
	}

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// A full session table refuses new flows without wedging their buckets:
// the insert that finds no room releases its bucket, so the same flow is
// refused again instead of hanging its worker on it.
static int
test_full_table_refuses_without_wedging(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 24500000000000ull);

	// In-window source ports are kept, so every flow takes a port of its
	// own and none is refused for a taken tuple.
	const uint64_t refused_before = nat64s_stat(env, NAT64S_INSERT_FAILED);
	uint64_t refused = refused_before;
	uint16_t port = 1024;
	size_t opened = 0;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	while (refused == refused_before && opened < 3000) {
		TEST_ASSERT_SUCCESS(
			nat64s_make_v6_syn(env, port, &in), "build failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		refused = nat64s_stat(env, NAT64S_INSERT_FAILED);
		if (refused == refused_before) {
			TEST_ASSERT(
				!dropped,
				"a flow must be opened while the table has room"
			);
			rte_pktmbuf_free(packet_to_mbuf(out));
		}
		++opened;
		++port;
	}
	TEST_ASSERT_EQUAL(
		refused, refused_before + 1, "the session table must fill up"
	);
	// The scenarios before this one keep the key slots of their expired
	// sessions, so a little less than a whole index of flows fits.
	TEST_ASSERT(
		opened >= 900,
		"nearly an index of flows must fit before one is refused: %zu",
		opened
	);
	TEST_ASSERT(
		dropped, "a flow beyond the table's capacity must be refused"
	);

	// The refused flow hashes to the bucket of the failed insert: it is
	// refused again, not stuck on a lock that insert left held.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, port - 1, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_INSERT_FAILED),
		refused_before + 2,
		"the refused flow must be refused again"
	);
	TEST_ASSERT(dropped, "the refused flow must be dropped again");

	// A flow opened before the table filled still translates.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 1024, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"a flow opened before the table filled must still translate"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// A flow refused for a full lan table leaves a wan entry that lives only
// as long as a retransmission of the client may take
//
// The wan entry goes first and holds the port; when the lan insert then
// finds no room the packet is dropped and the session never opened. The
// entry stays for the client's quick retransmission to complete the pair,
// and no longer: a remote's packet reaches the client through it only
// within that moment, never for the whole timeout (RFC6146 3.5.1.1 pairs
// the two entries of a session).
static int
test_unpaired_wan_entry_does_not_outlive_its_moment(struct nat64s_env *env) {
	const uint64_t sec = 1000000000ull;
	const uint64_t now = 27400000000000ull;
	dataplane_ut_set_time_ns(env->ut, now);
	fwtable_t *lan =
		fwstate_map_nat64_object_lan_table(&env->map->cp_object);

	// The lan table alone, filled with sessions of many other clients,
	// each towards its own port of the window, until flows of fresh
	// clients are refused one after another: every bucket has run out of
	// room.
	const uint16_t refused_port = 4000;
	size_t refused_in_a_row = 0;
	for (size_t idx = 0; idx < 40000 && refused_in_a_row < 200; idx++) {
		uint8_t other[16];
		nat64s_test_other_client(
			other, (uint8_t)(0x80 + (idx / 3072) % 0x40)
		);
		struct nat64state_lan_key key =
			nat64s_test_lan_key(1024 + idx % 3072);
		memcpy(key.src_addr, other, sizeof(key.src_addr));
		struct nat64state_value entry = {0};
		entry.updated_at = now;
		entry.last_ttl = 300ull * sec;
		rwlock_t *lock = NULL;
		int64_t inserted = fwtable_insert(
			lan, 0, now, 300ull * sec, &key, &entry, &lock
		);
		if (lock != NULL) {
			rwlock_write_unlock(lock);
		}
		refused_in_a_row = inserted < 0 ? refused_in_a_row + 1 : 0;
	}
	TEST_ASSERT(
		refused_in_a_row >= 200,
		"the lan table must be saturated: %zu",
		refused_in_a_row
	);

	// The client's SYN finds room in the wan table and none in the lan
	// one: it is refused, and leaves the wan entry of its flow behind.
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	uint64_t refused = nat64s_stat(env, NAT64S_INSERT_FAILED);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, refused_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(dropped, "the SYN must be refused");
	TEST_ASSERT_NULL(out, "the SYN must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_INSERT_FAILED),
		refused + 1,
		"the refused SYN must be counted"
	);

	// An in-window port is kept, so the flow's wan entry is the one its
	// port names.
	fwtable_t *wan =
		fwstate_map_nat64_object_wan_table(&env->map->cp_object);
	struct nat64state_wan_key wan_key = nat64s_test_wan_key(refused_port);
	TEST_ASSERT(
		nat64s_test_entry_live(wan, now, &wan_key),
		"the wan entry must stand for a retransmission of the client"
	);
	TEST_ASSERT(
		!nat64s_test_entry_live(wan, now + 2 * sec, &wan_key),
		"the wan entry must not outlive the retransmission window"
	);
	return TEST_SUCCESS;
}

// Timeouts left unset reach the dataplane unset, and each resolves there
// to the default of its own lifetime: an echo session lives a minute, a
// TCP session the remote has not answered and one both ends have closed
// four minutes, a UDP session five, and a TCP session the remote has
// answered over two hours. Every flow has a twin probed just past its
// default where the first is probed just short of it.
static int
test_default_timeouts_follow_each_knob(struct nat64s_env *env) {
	const struct nat64s_env_settings defaults = {
		.port_lo = 1024,
		.port_hi = 4096,
		.timeouts = {0},
	};
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &defaults), "reconfigure failed"
	);

	const uint64_t base = 25000000000000ull;
	const uint64_t sec = 1000000000ull;
	struct nat64s_test_session unanswered[2] = {0};
	struct nat64s_test_session closed[2] = {0};
	struct nat64s_test_session established[2] = {0};
	struct nat64s_test_session datagram[2] = {0};
	uint16_t echoed[2] = {0};

	// Every flow opens at one instant; the twins differ in nothing but
	// when they are probed.
	for (int twin = 0; twin < 2; ++twin) {
		TEST_ASSERT_SUCCESS(
			nat64s_open_session(
				env, base, 2030 + twin, &unanswered[twin]
			),
			"open"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_establish_session(
				env, base, 2032 + twin, &established[twin]
			),
			"establish"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_open_udp(
				env, base, 2034 + twin, &datagram[twin]
			),
			"open"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_open_echo(env, base, 2036 + twin, &echoed[twin]),
			"open"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_establish_session(
				env, base, 2038 + twin, &closed[twin]
			),
			"establish"
		);
		TEST_ASSERT(
			nat64s_send_segment_at(
				env,
				base,
				&closed[twin],
				true,
				RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
			) == 1,
			"the client's FIN must be translated"
		);
		TEST_ASSERT(
			nat64s_send_segment_at(
				env,
				base,
				&closed[twin],
				false,
				RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
			) == 1,
			"the remote's FIN must be translated"
		);
	}

	// A minute: the echo sessions part on either side of it.
	TEST_ASSERT(
		nat64s_send_echo_reply_at(env, base + 59 * sec, echoed[0]) == 1,
		"an echo session must live its default of a minute"
	);
	TEST_ASSERT(
		nat64s_send_echo_reply_at(env, base + 61 * sec, echoed[1]) == 0,
		"an echo session must expire after its default of a minute"
	);

	// Four minutes: the sessions the remote has not answered, and the
	// ones both ends have closed.
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 239 * sec,
			&unanswered[0],
			false,
			RTE_TCP_ACK_FLAG
		) == 1,
		"an unanswered session must live its default of four minutes"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 239 * sec,
			&closed[0],
			false,
			RTE_TCP_ACK_FLAG
		) == 1,
		"a closed session must live its default of four minutes"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 241 * sec,
			&unanswered[1],
			false,
			RTE_TCP_ACK_FLAG
		) == 0,
		"an unanswered session must expire after its default of four "
		"minutes"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 241 * sec,
			&closed[1],
			false,
			RTE_TCP_ACK_FLAG
		) == 0,
		"a closed session must expire after its default of four minutes"
	);

	// Five minutes: the UDP sessions.
	TEST_ASSERT(
		nat64s_send_udp_at(
			env, base + 299 * sec, &datagram[0], false
		) == 1,
		"a UDP session must live its default of five minutes"
	);
	TEST_ASSERT(
		nat64s_send_udp_at(
			env, base + 301 * sec, &datagram[1], false
		) == 0,
		"a UDP session must expire after its default of five minutes"
	);

	// Two hours and four minutes: the sessions the remote has answered.
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 7439 * sec,
			&established[0],
			false,
			RTE_TCP_ACK_FLAG
		) == 1,
		"an established session must live its default"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 7441 * sec,
			&established[1],
			false,
			RTE_TCP_ACK_FLAG
		) == 0,
		"an established session must expire after its default"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// Move a built packet's destination under the Well-Known Prefix.
static void
nat64s_test_under_well_known_prefix(struct packet *packet) {
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(packet),
		struct rte_ipv6_hdr *,
		packet->network_header.offset
	);
	memcpy(ipv6->dst_addr, well_known_prefixes[0], 12);
}

// Under the Well-Known Prefix only global IPv4 addresses cross (RFC
// 6052 3.1).
//
// A source or destination standing for an address of a block no global
// traffic uses is refused and counted, whatever the configuration
// carries. A global address translates as under any other prefix, and a
// network-specific prefix still carries a documentation address.
static int
test_well_known_prefix_refuses_non_global(struct nat64s_env *env) {
	const struct nat64s_env_settings well_known = {
		.port_lo = 1024,
		.port_hi = 4096,
		.timeouts = NAT64S_TEST_TIMEOUTS,
		.well_known = true,
	};
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &well_known), "reconfigure failed"
	);
	dataplane_ut_set_time_ns(env->ut, 25600000000000ull);

	const uint8_t private_remote[4] = {10, 1, 2, 3};
	const uint8_t public_remote[4] = {8, 8, 8, 8};
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to(env, 2021, private_remote, &in),
		"build failed"
	);
	nat64s_test_under_well_known_prefix(in);
	uint64_t refused = nat64s_stat(env, NAT64S_NON_GLOBAL);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"a private address under the Well-Known Prefix must be refused"
	);
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_NON_GLOBAL),
		refused + 1,
		"the refused destination must be counted"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to(env, 2022, public_remote, &in),
		"build failed"
	);
	nat64s_test_under_well_known_prefix(in);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"a global address under the Well-Known Prefix must translate"
	);
	TEST_ASSERT_NOT_NULL(
		out, "the global destination's SYN must translate"
	);
	struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv4_hdr *,
		out->network_header.offset
	);
	uint32_t public_addr = 0;
	memcpy(&public_addr, public_remote, sizeof(public_addr));
	TEST_ASSERT_EQUAL(
		ipv4->dst_addr,
		public_addr,
		"the translated destination must be the public remote"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The anycast addresses of a reserved block are global all the same.
	const uint8_t anycast_remote[4] = {192, 0, 0, 10};
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to(env, 2025, anycast_remote, &in),
		"build failed"
	);
	nat64s_test_under_well_known_prefix(in);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"a global anycast address of a reserved block must translate"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// A network-specific prefix beside it carries a documentation
	// address as before.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to2(env, 2026, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"a documentation address under a network-specific prefix must "
		"translate"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);

	// A source is held to the rule although no config carries the
	// Well-Known Prefix.
	uint8_t hidden_source[16];
	memcpy(hidden_source, well_known_prefixes[0], NAT64S_PREFIX_LEN);
	const uint8_t private_source[4] = {10, 9, 8, 7};
	memcpy(hidden_source + NAT64S_PREFIX_LEN,
	       private_source,
	       sizeof(private_source));
	refused = nat64s_stat(env, NAT64S_NON_GLOBAL);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_from(env, hidden_source, 2027, remote4, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"a source around a private address under the Well-Known Prefix "
		"must be refused"
	);
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_NON_GLOBAL),
		refused + 1,
		"the refused source must be counted"
	);
	return TEST_SUCCESS;
}

// A client packet sourced from an address no router forwards — the
// unspecified, loopback, link-local, multicast, IPv4-compatible or
// IPv4-mapped ones — or
// sent to one no unicast packet can be sent to is refused before it can
// take a session: neither table holds an entry for it.
//
// The translation would give such a packet a pool source and a routable
// remote, letting through what must not cross a router, and every varied
// tuple of it would spend a slot of the session tables.
static int
test_unroutable_addresses_take_no_session(struct nat64s_env *env) {
	const uint64_t now = 25800000000000ull;
	dataplane_ut_set_time_ns(env->ut, now);
	// A port inside the window is the one the session would keep, so the
	// entry it would take in either table is known.
	const uint16_t port = 2900;
	fwtable_t *lan =
		fwstate_map_nat64_object_lan_table(&env->map->cp_object);
	fwtable_t *wan =
		fwstate_map_nat64_object_wan_table(&env->map->cp_object);

	const uint8_t unspecified[16] = {0};
	uint8_t loopback[16] = {0};
	loopback[15] = 1;
	uint8_t link_local[16] = {0xfe, 0x80};
	link_local[15] = 1;
	uint8_t multicast[16] = {0xff, 0x02};
	multicast[15] = 1;
	uint8_t ipv4_mapped[16] = {0};
	ipv4_mapped[10] = 0xff;
	ipv4_mapped[11] = 0xff;
	ipv4_mapped[12] = 127;
	ipv4_mapped[15] = 1;
	// An IPv4-compatible address, deprecated: an IPv4 one behind twelve
	// zero bytes. Its last byte is neither zero nor one, so it is neither
	// the unspecified address nor the loopback one.
	uint8_t ipv4_compatible[16] = {0};
	ipv4_compatible[12] = 192;
	ipv4_compatible[13] = 0;
	ipv4_compatible[14] = 2;
	ipv4_compatible[15] = 5;
	const uint8_t *const sources[] = {
		unspecified,
		loopback,
		link_local,
		multicast,
		ipv4_compatible,
		ipv4_mapped,
	};
	const uint8_t this_network[4] = {0, 1, 2, 3};
	const uint8_t host_loopback[4] = {127, 0, 0, 1};
	const uint8_t link_local4[4] = {169, 254, 1, 1};
	const uint8_t group[4] = {224, 0, 0, 1};
	const uint8_t reserved[4] = {240, 0, 0, 1};
	const uint8_t broadcast[4] = {255, 255, 255, 255};
	// The link-local block among them, whatever prefix stands for it
	// (RFC3927 2.7).
	const uint8_t *const destinations[] = {
		this_network,
		host_loopback,
		link_local4,
		group,
		reserved,
		broadcast,
	};

	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	uint64_t refused = nat64s_stat(env, NAT64S_NON_GLOBAL);
	for (size_t i = 0; i < sizeof(sources) / sizeof(sources[0]); ++i) {
		TEST_ASSERT_SUCCESS(
			nat64s_make_v6_syn_from(
				env, sources[i], port, remote4, &in
			),
			"build failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		TEST_ASSERT(
			dropped, "a source no router forwards must be refused"
		);
		TEST_ASSERT_NULL(out, "the packet must not be translated");

		struct nat64state_lan_key lan_key = nat64s_test_lan_key(port);
		memcpy(lan_key.src_addr, sources[i], sizeof(lan_key.src_addr));
		TEST_ASSERT(
			!nat64s_test_entry_live(lan, now, &lan_key),
			"a refused source must take no lan entry"
		);
	}
	struct nat64state_wan_key wan_key = nat64s_test_wan_key(port);
	TEST_ASSERT(
		!nat64s_test_entry_live(wan, now, &wan_key),
		"a refused source must take no wan entry"
	);

	for (size_t i = 0; i < sizeof(destinations) / sizeof(destinations[0]);
	     ++i) {
		TEST_ASSERT_SUCCESS(
			nat64s_make_v6_syn_to(env, port, destinations[i], &in),
			"build failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		TEST_ASSERT(
			dropped,
			"an address no unicast packet can be sent to must be "
			"refused"
		);
		TEST_ASSERT_NULL(out, "the packet must not be translated");

		struct nat64state_lan_key lan_key = nat64s_test_lan_key(port);
		memcpy(lan_key.dst_addr + NAT64S_PREFIX_LEN,
		       destinations[i],
		       sizeof(host_loopback));
		TEST_ASSERT(
			!nat64s_test_entry_live(lan, now, &lan_key),
			"a refused destination must take no lan entry"
		);
		wan_key = nat64s_test_wan_key(port);
		memcpy(&wan_key.remote_addr,
		       destinations[i],
		       sizeof(host_loopback));
		TEST_ASSERT(
			!nat64s_test_entry_live(wan, now, &wan_key),
			"a refused destination must take no wan entry"
		);
	}

	// An error is held to the source rule all the same. It quotes the
	// suite's session, which an error from the client's own address
	// translates through.
	TEST_ASSERT_SUCCESS(nat64s_test_warm_session(env), "warm-up failed");
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big(env, CLIENT_PORT, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"an error from the client's own address must translate"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big(env, CLIENT_PORT, &in),
		"build failed"
	);
	struct rte_ipv6_hdr *outer = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct rte_ipv6_hdr *,
		in->network_header.offset
	);
	memcpy(outer->src_addr, link_local, sizeof(outer->src_addr));
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped, "an error from a link-local source must be refused"
	);
	TEST_ASSERT_NULL(out, "the error must not be translated");

	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_NON_GLOBAL),
		refused + sizeof(sources) / sizeof(sources[0]) +
			sizeof(destinations) / sizeof(destinations[0]) + 1,
		"every refused address must be counted"
	);

	// A multicast prefix is no translation prefix. Configured all the
	// same, it lets no multicast destination through: the dataplane is
	// held to the rule whatever the configuration carries.
	struct nat64s_env_settings multicast_round = nat64s_suite_settings;
	multicast_round.multicast_prefix = true;
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &multicast_round),
		"reconfigure failed"
	);
	refused = nat64s_stat(env, NAT64S_NON_GLOBAL);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	struct rte_ipv6_hdr *syn = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct rte_ipv6_hdr *,
		in->network_header.offset
	);
	memcpy(syn->dst_addr, multicast_prefixes[0], NAT64S_PREFIX_LEN);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"a multicast destination must be refused under a "
		"multicast prefix too"
	);
	TEST_ASSERT_NULL(out, "the packet must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_NON_GLOBAL),
		refused + 1,
		"the refused multicast destination must be counted"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);

	// The same port towards a forwardable remote, from a forwardable
	// source, takes both entries.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "routable addresses must translate");
	rte_pktmbuf_free(packet_to_mbuf(out));
	struct nat64state_lan_key lan_key = nat64s_test_lan_key(port);
	wan_key = nat64s_test_wan_key(port);
	TEST_ASSERT(
		nat64s_test_entry_live(lan, now, &lan_key),
		"the routable flow's lan entry must be there"
	);
	TEST_ASSERT(
		nat64s_test_entry_live(wan, now, &wan_key),
		"the routable flow's wan entry must be there"
	);
	return TEST_SUCCESS;
}

// A session is served while the configuration still holds its identity:
// its public address in the pool, its prefix among the prefixes.
//
// An update that takes either away leaves the session unserved on both
// sides, its packets dropped and counted, while a flow opened afterwards
// translates under the new identity. The session is served again once an
// update brings its identity back.
static int
test_session_outlives_its_pool_address(struct nat64s_env *env) {
	const uint64_t now = 25900000000000ull;
	dataplane_ut_set_time_ns(env->ut, now);
	// A port inside the window is the one the session keeps.
	const uint16_t port = 2902;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the flow must translate under the suite's pool");
	rte_pktmbuf_free(packet_to_mbuf(out));

	struct nat64s_env_settings other = nat64s_suite_settings;
	other.pool = other_pool;
	other.pool_count = 1;
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &other), "reconfigure failed"
	);
	uint64_t gone = nat64s_stat(env, NAT64S_SESSION_GONE);

	// The remote's reply to the address the pool no longer holds.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"a reply to an address that left the pool must be dropped"
	);
	TEST_ASSERT_NULL(out, "the reply must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_SESSION_GONE),
		gone + 1,
		"the dropped reply must be counted"
	);

	// The remote's error about the session.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(dropped, "an error about the session must be dropped");
	TEST_ASSERT_NULL(out, "the error must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_SESSION_GONE),
		gone + 2,
		"the dropped error must be counted"
	);

	// The client's next packet of the session.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, port, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped, "the client's packet of the session must be dropped"
	);
	TEST_ASSERT_NULL(out, "the packet must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_SESSION_GONE),
		gone + 3,
		"the dropped packet must be counted"
	);

	// The client's error about the session.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped, "the client's error about the session must be dropped"
	);
	TEST_ASSERT_NULL(out, "the error must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_SESSION_GONE),
		gone + 4,
		"the dropped error must be counted"
	);

	// A flow opened afterwards takes an address of the new pool.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, port + 1, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "a new flow must translate under the new pool");
	struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv4_hdr *,
		out->network_header.offset
	);
	TEST_ASSERT_EQUAL(
		ipv4->src_addr,
		other_pool_addr,
		"the new flow must leave under an address of the new pool"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The address back in the pool, the session is served again, in a
	// pool of several addresses whatever order they are given in; the
	// flow opened under the other address stays served too.
	struct nat64s_env_settings both = nat64s_suite_settings;
	both.pool = both_pools;
	both.pool_count = 2;
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &both), "reconfigure failed"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"a session whose address is one of the pool's again must answer"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port + 1, &in), "build failed"
	);
	// That flow leaves under the other address of the pool.
	struct rte_ipv4_hdr *reply = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct rte_ipv4_hdr *,
		in->network_header.offset
	);
	reply->dst_addr = other_pool_addr;
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"a session whose address is in a pool of several must answer"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// A pool whose addresses order one way as the numbers they stand
	// for and the other way as the words the shared memory holds: the
	// session is found by the latter order alone.
	struct nat64s_env_settings wider = nat64s_suite_settings;
	wider.pool = wider_pool;
	wider.pool_count = 2;
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &wider), "reconfigure failed"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the session must be found in a pool of several");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The prefix of the session is part of its identity the same way: an
	// update that drops it leaves the session unserved although its
	// address stayed in the pool.
	struct nat64s_env_settings other_prefix = nat64s_suite_settings;
	other_prefix.second_prefix_only = true;
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &other_prefix), "reconfigure failed"
	);
	gone = nat64s_stat(env, NAT64S_SESSION_GONE);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped, "a session whose prefix was dropped must be unserved"
	);
	TEST_ASSERT_NULL(out, "the reply must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_SESSION_GONE),
		gone + 1,
		"the reply under a dropped prefix must be counted"
	);

	// An empty pool serves no session and gives a new flow no address.
	struct nat64s_env_settings empty = nat64s_suite_settings;
	empty.pool = other_pool;
	empty.pool_count = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &empty), "reconfigure failed"
	);
	gone = nat64s_stat(env, NAT64S_SESSION_GONE);
	uint64_t no_address = nat64s_stat(env, NAT64S_POOL_EMPTY);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(dropped, "no session is served by an empty pool");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_SESSION_GONE),
		gone + 1,
		"the reply to an empty pool must be counted"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, port + 3, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(dropped, "a new flow must not translate by an empty pool");
	TEST_ASSERT_NULL(out, "the new flow must not be translated");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_POOL_EMPTY),
		no_address + 1,
		"a new flow without an address must be counted"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the session must be served again");
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// A Fragmentation Needed error that carries no next-hop MTU, as a router
// implementing no RFC 1191 sends it, gets one from the length of the
// packet it quotes: the greatest plateau value below that length, and the
// minimum IPv6 MTU where no value fits.
static int
test_legacy_fragmentation_needed_derives_mtu(struct nat64s_env *env) {
	// Limits wide enough to leave the derived figure to the error.
	struct nat64s_env_settings jumbo = nat64s_suite_settings;
	jumbo.mtu_ipv4 = 9000;
	jumbo.mtu_ipv6 = 9000;
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &jumbo), "reconfigure failed"
	);
	const uint64_t now = 25950000000000ull;
	dataplane_ut_set_time_ns(env->ut, now);
	TEST_ASSERT_SUCCESS(nat64s_test_warm_session(env), "warm-up failed");

	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	for (size_t i = 0;
	     i < sizeof(quoted_lengths) / sizeof(quoted_lengths[0]);
	     ++i) {
		TEST_ASSERT_SUCCESS(
			nat64s_make_v4_frag_needed_without_mtu(
				env,
				env->allocated_port,
				quoted_lengths[i].total_length,
				&in
			),
			"build failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		TEST_ASSERT(!dropped, "the error must translate");
		struct yanet_icmp6_hdr *icmp6 = rte_pktmbuf_mtod_offset(
			packet_to_mbuf(out),
			struct yanet_icmp6_hdr *,
			out->transport_header.offset
		);
		TEST_ASSERT_EQUAL(
			rte_be_to_cpu_32(icmp6->yanet_icmp6_mtu),
			quoted_lengths[i].ipv6_mtu,
			"the translated error must carry the derived MTU"
		);
		rte_pktmbuf_free(packet_to_mbuf(out));
	}

	// A next-hop MTU the router did send is left to the translation.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed_without_mtu(
			env, env->allocated_port, 1500, &in
		),
		"build failed"
	);
	struct yanet_icmp_hdr *icmp4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct yanet_icmp_hdr *,
		in->transport_header.offset
	);
	icmp4->yanet_icmp_nextmtu = rte_cpu_to_be_16(1400);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the error must translate");
	struct yanet_icmp6_hdr *icmp6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct yanet_icmp6_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_32(icmp6->yanet_icmp6_mtu),
		1420u,
		"a next-hop MTU the router sent must translate unchanged"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// Send one packet of a client's flow to the remote — a UDP datagram or a
// TCP SYN — and return the external identity the flow left with: the
// address as four bytes in network order, and the port.
static int
nat64s_test_external_identity(
	struct nat64s_env *env,
	const uint8_t client6[16],
	uint16_t sport,
	bool tcp,
	uint8_t external[4],
	uint16_t *external_port
) {
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, client6, sport, remote4, REMOTE_PORT, tcp, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the packet must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the packet must be translated");
	struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv4_hdr *,
		out->network_header.offset
	);
	// A TCP header and a UDP one both open with their two ports.
	rte_be16_t *ports = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out), rte_be16_t *, out->transport_header.offset
	);
	memcpy(external, &ipv4->src_addr, 4);
	*external_port = rte_be_to_cpu_16(ports[0]);
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// Check that a hairpinned packet came back to the given client, from the
// given external identity under the prefix, on the ports it left with and
// with the given TCP flags, and release it. A flag byte of zero is not
// checked.
static int
nat64s_test_assert_hairpinned_to(
	struct packet *out,
	const uint8_t client6[16],
	uint16_t client_port,
	const uint8_t external[4],
	uint16_t external_port,
	uint8_t flags
) {
	TEST_ASSERT_NOT_NULL(
		out, "a hairpinned packet must be translated back"
	);
	TEST_ASSERT_EQUAL(
		out->network_header.type,
		rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6),
		"a hairpinned packet must come back as IPv6"
	);
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv6_hdr *,
		out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, client6, 16) == 0,
		"a hairpinned packet must reach the client its address stands "
		"for"
	);
	TEST_ASSERT(
		memcmp(ipv6->src_addr, nat64_prefix, 12) == 0 &&
			memcmp(&ipv6->src_addr[12], external, 4) == 0,
		"a hairpinned packet must carry its sender's external address "
		"under the prefix"
	);
	struct rte_tcp_hdr *segment = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(segment->dst_port),
		client_port,
		"a hairpinned packet must return to the client's own port"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(segment->src_port),
		external_port,
		"a hairpinned packet must keep its sender's external port"
	);
	if (flags != 0) {
		TEST_ASSERT_EQUAL(
			segment->tcp_flags,
			flags,
			"a hairpinned segment must keep its flags"
		);
	}
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// A second client, the peer the first one hairpins to.
static const uint8_t peer_addr[16] = {
	0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x02
};

// A client addressing another client's external address reaches that
// client through the translator (RFC 6146 3.8): the packet is translated
// once, then processed as the IPv4 side receives a packet. It therefore
// arrives only while the other client has a session towards the sender's
// external address, the rule every packet from that side meets, and is
// counted as missed until then.
//
// Both clients send, as peers punching through a translator do: the first
// packet of one is missed, since the other has no session towards it yet,
// and the ones after that arrive both ways.
static int
test_hairpin_reaches_peer_with_session(struct nat64s_env *env) {
	const uint64_t base = 13000000000000ull;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	// Each client's flow to the remote gives it an external identity.
	dataplane_ut_set_time_ns(env->ut, base);
	uint8_t own[4] = {0};
	uint16_t own_port = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_external_identity(
			env, client_addr, 6011, false, own, &own_port
		),
		"external identity"
	);
	uint8_t other[4] = {0};
	uint16_t other_port = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_external_identity(
			env, peer_addr, 6012, false, other, &other_port
		),
		"external identity"
	);
	TEST_ASSERT(
		memcmp(own, other, sizeof(own)) != 0 || own_port != other_port,
		"the two clients must hold distinct external identities"
	);

	// To the peer's external address: the peer has no session towards this
	// client's, so the hairpinned packet is missed and counted.
	uint64_t missed = nat64s_stat(env, NAT64S_HAIRPIN_MISSED);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, client_addr, 6011, other, other_port, false, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(dropped, "a hairpin without a session must be dropped");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_HAIRPIN_MISSED),
		missed + 1,
		"a missed hairpin must be counted"
	);

	// The peer to this client's external address: this client has a session
	// towards the peer's now, so the hairpinned packet arrives.
	uint64_t hairpinned = nat64s_stat(env, NAT64S_HAIRPINNED);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, peer_addr, 6012, own, own_port, false, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "a hairpin with a session must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_hairpinned_to(
			out, client_addr, 6011, other, other_port, 0
		),
		"translated back"
	);
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_HAIRPINNED),
		hairpinned + 1,
		"a hairpin that arrives must be counted"
	);

	// And back the other way.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, client_addr, 6011, other, other_port, false, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "a hairpin with a session must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_hairpinned_to(
			out, peer_addr, 6012, own, own_port, 0
		),
		"translated back"
	);
	return TEST_SUCCESS;
}

// Two clients open a TCP session through each other's external address.
// Each SYN is hairpinned, and reaches the other only once the other has
// sent towards it: the first is missed, and the handshake that follows is
// the simultaneous open of RFC 6146 3.5.2.2.
static int
test_hairpin_tcp_between_peers(struct nat64s_env *env) {
	const uint64_t base = 13100000000000ull;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	dataplane_ut_set_time_ns(env->ut, base);
	uint8_t own[4] = {0};
	uint16_t own_port = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_external_identity(
			env, client_addr, 6021, true, own, &own_port
		),
		"external identity"
	);
	uint8_t other[4] = {0};
	uint16_t other_port = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_external_identity(
			env, peer_addr, 6022, true, other, &other_port
		),
		"external identity"
	);

	// The peer's SYN is missed: this client has sent nothing towards the
	// peer's external address yet.
	uint64_t missed = nat64s_stat(env, NAT64S_HAIRPIN_MISSED);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, peer_addr, 6022, own, own_port, true, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(dropped, "a hairpin without a session must be dropped");
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_HAIRPIN_MISSED),
		missed + 1,
		"a missed hairpin must be counted"
	);

	// This client's SYN reaches the peer, which has a session towards this
	// client's external address now that it has sent.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, client_addr, 6021, other, other_port, true, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "a hairpin with a session must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_hairpinned_to(
			out, peer_addr, 6022, own, own_port, RTE_TCP_SYN_FLAG
		),
		"translated back"
	);

	// The peer's answer reaches this client in turn.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, peer_addr, 6022, own, own_port, true, &in
		),
		"build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_SYN_FLAG | RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "a hairpin with a session must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_hairpinned_to(
			out,
			client_addr,
			6021,
			other,
			other_port,
			RTE_TCP_SYN_FLAG | RTE_TCP_ACK_FLAG
		),
		"translated back"
	);

	// And the client's acknowledgement closes the handshake.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, client_addr, 6021, other, other_port, true, &in
		),
		"build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "a hairpin with a session must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_hairpinned_to(
			out, peer_addr, 6022, own, own_port, RTE_TCP_ACK_FLAG
		),
		"translated back"
	);

	return TEST_SUCCESS;
}

// Build a parsed ICMPv6 echo request with the given identifier from the
// given client to the remote under the NAT64 prefix, carrying the given
// payload behind its echo header.
static int
nat64s_make_v6_echo_to(
	struct nat64s_env *env,
	const uint8_t client6[16],
	const uint8_t remote[4],
	uint16_t ident,
	const uint8_t *payload,
	size_t payload_len,
	struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");
	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv6_hdr) + 8 +
			payload_len
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));
	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);
	struct rte_ipv6_hdr *ipv6 = (struct rte_ipv6_hdr *)(ether + 1);
	memcpy(ipv6->src_addr, client6, 16);
	memcpy(ipv6->dst_addr, nat64_prefix, 12);
	memcpy(&ipv6->dst_addr[12], remote, 4);
	ipv6->proto = IPPROTO_ICMPV6;
	ipv6->payload_len = rte_cpu_to_be_16(8 + payload_len);
	uint8_t *icmp = (uint8_t *)(ipv6 + 1);
	icmp[0] = 128; // echo request
	if (payload_len != 0) {
		memcpy(icmp + 8, payload, payload_len);
	}
	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	// Identifier past parse so the checksum need not be valid.
	rte_be16_t *idp = (rte_be16_t *)(icmp + 4);
	*idp = rte_cpu_to_be_16(ident);
	*out = packet;
	return TEST_SUCCESS;
}

// Build a parsed ICMPv6 destination-unreachable error, port unreachable,
// from the given client to the remote under the NAT64 prefix, quoting the
// UDP datagram that remote sent to the client's port.
static int
nat64s_make_v6_error_quoting_datagram(
	struct nat64s_env *env,
	const uint8_t client6[16],
	const uint8_t remote[4],
	uint16_t quoted_src_port,
	uint16_t client_port,
	struct packet **out
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(env->ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");
	size_t icmp_len =
		8 + sizeof(struct rte_ipv6_hdr) + sizeof(struct rte_udp_hdr);
	uint8_t *data = (uint8_t *)rte_pktmbuf_append(
		mbuf,
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv6_hdr) +
			icmp_len
	);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, rte_pktmbuf_data_len(mbuf));
	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);
	struct rte_ipv6_hdr *ipv6 = (struct rte_ipv6_hdr *)(ether + 1);
	memcpy(ipv6->src_addr, client6, 16);
	memcpy(ipv6->dst_addr, nat64_prefix, 12);
	memcpy(&ipv6->dst_addr[12], remote, 4);
	ipv6->proto = IPPROTO_ICMPV6;
	ipv6->payload_len = rte_cpu_to_be_16(icmp_len);
	uint8_t *icmp = (uint8_t *)(ipv6 + 1);
	icmp[0] = 1; // destination unreachable
	icmp[1] = 4; // port unreachable, ICMPv6's code for it
	struct rte_ipv6_hdr *emb = (struct rte_ipv6_hdr *)(icmp + 8);
	memcpy(emb->src_addr, nat64_prefix, 12);
	memcpy(&emb->src_addr[12], remote, 4);
	memcpy(emb->dst_addr, client6, 16);
	emb->proto = IPPROTO_UDP;
	emb->payload_len = rte_cpu_to_be_16(sizeof(struct rte_udp_hdr));
	struct rte_udp_hdr *emb_udp = (struct rte_udp_hdr *)(emb + 1);
	emb_udp->src_port = rte_cpu_to_be_16(quoted_src_port);
	emb_udp->dst_port = rte_cpu_to_be_16(client_port);
	emb_udp->dgram_len = rte_cpu_to_be_16(sizeof(struct rte_udp_hdr));
	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*out = packet;
	return TEST_SUCCESS;
}

// An echo request addressed to a pool address comes back through the
// hairpin as the echo it is: the wan side reads an echo by its type,
// never as an error by what its payload holds. So a payload shaped like
// the packet an error quotes, one naming a peer's session, sends nothing
// to that peer.
//
// The suite's pool holds one address, so the peer's external identity is
// the client's own here: the echo is addressed to the client itself, and
// comes back to it.
static int
test_hairpin_echo_returns_to_its_sender(struct nat64s_env *env) {
	const uint64_t base = 13200000000000ull;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	dataplane_ut_set_time_ns(env->ut, base);
	// The peer's datagram flow to the remote gives it an external
	// identity for the payload to name.
	uint8_t other[4] = {0};
	uint16_t other_port = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_external_identity(
			env, peer_addr, 6043, false, other, &other_port
		),
		"external identity"
	);

	// The payload: an IPv4 header and a UDP header, as an error quotes
	// the client's outbound packet, naming the peer's flow.
	uint8_t shaped[28] = {0};
	shaped[0] = 0x45;
	shaped[8] = 64;
	shaped[9] = IPPROTO_UDP;
	memcpy(&shaped[12], other, 4);
	memcpy(shaped + 16, remote4, 4);
	rte_be16_t *ports = (rte_be16_t *)(shaped + 20);
	ports[0] = rte_cpu_to_be_16(other_port);
	ports[1] = rte_cpu_to_be_16(REMOTE_PORT);
	ports[2] = rte_cpu_to_be_16(sizeof(struct rte_udp_hdr));

	// The client echoes its own external identity.
	uint64_t hairpinned = nat64s_stat(env, NAT64S_HAIRPINNED);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo_to(
			env,
			client_addr,
			other,
			6041,
			shaped,
			sizeof(shaped),
			&in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "a hairpinned echo must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "a hairpinned echo must come back");
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv6_hdr *,
		out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, client_addr, 16) == 0,
		"an echo to the client's own external identity must return to "
		"that "
		"client, whatever its payload holds"
	);
	uint8_t *icmp6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out), uint8_t *, out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		icmp6[0],
		128,
		"a hairpinned echo must come back as the echo request it is"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(*(rte_be16_t *)(icmp6 + 4)),
		6041,
		"a hairpinned echo must return under the client's own "
		"identifier"
	);
	TEST_ASSERT(
		memcmp(icmp6 + 8, shaped, sizeof(shaped)) == 0,
		"a hairpinned echo must carry its payload untouched"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_HAIRPINNED),
		hairpinned + 1,
		"a hairpinned echo must be counted"
	);
	return TEST_SUCCESS;
}

// Send one client's echo request to the remote under the given
// identifier, and return the external identity its echo session left with.
static int
nat64s_test_echo_external_identity(
	struct nat64s_env *env,
	const uint8_t client6[16],
	uint16_t ident,
	uint8_t external[4],
	uint16_t *external_ident
) {
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo_from(env, client6, ident, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the echo must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the echo must be translated");
	struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv4_hdr *,
		out->network_header.offset
	);
	struct rte_icmp_hdr *icmp4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_icmp_hdr *,
		out->transport_header.offset
	);
	memcpy(external, &ipv4->src_addr, 4);
	*external_ident = rte_be_to_cpu_16(icmp4->icmp_ident);
	rte_pktmbuf_free(packet_to_mbuf(out));
	return TEST_SUCCESS;
}

// With several pool addresses an echo to a peer's external identity reaches
// the peer through the hairpin, under the rule UDP and TCP follow: the
// peer must hold an echo session towards the client's external identity,
// under the same identifier. The identifier lies inside the translated
// window, so it is kept, and names both sessions.
static int
test_hairpin_echo_reaches_the_peer_through_another_pool_address(
	struct nat64s_env *env
) {
	struct nat64s_env_settings both = nat64s_suite_settings;
	both.pool = both_pools;
	both.pool_count = 2;
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &both), "reconfigure failed"
	);

	// After the looped-error scenario's echo session, under the same
	// identifier, has expired: its entry would else take the tuple.
	const uint64_t base = 22400000000000ull;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	// Each client's echo to the remote gives it an external identity.
	dataplane_ut_set_time_ns(env->ut, base);
	uint8_t own[4] = {0};
	uint16_t own_ident = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_external_identity(
			env, client_addr, 2000, own, &own_ident
		),
		"external identity"
	);
	uint8_t other[4] = {0};
	uint16_t other_ident = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_echo_external_identity(
			env, peer_addr, 2000, other, &other_ident
		),
		"external identity"
	);
	TEST_ASSERT_EQUAL(
		own_ident, 2000, "an identifier inside the window must be kept"
	);
	TEST_ASSERT_EQUAL(
		other_ident,
		2000,
		"an identifier inside the window must be kept"
	);
	TEST_ASSERT(
		memcmp(own, other, sizeof(own)) != 0,
		"the two clients must draw different pool addresses for this "
		"to mean anything"
	);

	// The peer's echo to the client's external identity is missed: the
	// client holds no echo session towards the peer yet.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo_to(env, peer_addr, own, 2000, NULL, 0, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(dropped, "the peer's first echo must be missed");

	// The client's echo to the peer's external identity reaches the peer.
	uint64_t hairpinned = nat64s_stat(env, NAT64S_HAIRPINNED);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo_to(
			env, client_addr, other, 2000, NULL, 0, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"an echo to a peer's external identity must not be dropped"
	);
	TEST_ASSERT_NOT_NULL(out, "it must be translated back");
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv6_hdr *,
		out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, peer_addr, 16) == 0,
		"an echo to a peer's external identity must reach that peer"
	);
	uint8_t *icmp6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out), uint8_t *, out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		icmp6[0], 128, "it must arrive as the echo request it is"
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(*(rte_be16_t *)(icmp6 + 4)),
		2000,
		"it must arrive under the identifier the peer echoes by"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_HAIRPINNED),
		hairpinned + 1,
		"a hairpinned echo must be counted"
	);

	// The client holds an echo session towards the peer now, so the peer's
	// echo arrives in turn.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo_to(env, peer_addr, own, 2000, NULL, 0, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped, "the peer's echo must arrive once the client sent"
	);
	TEST_ASSERT_NOT_NULL(out, "it must be translated back");
	ipv6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv6_hdr *,
		out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, client_addr, 16) == 0,
		"the peer's echo must reach the client"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// An ICMPv6 error about a packet the client received from a peer's
// external address is hairpinned to that peer, as the IPv4 side delivers
// an error: through the peer's session towards the client.
static int
test_hairpin_error_reaches_the_peer(struct nat64s_env *env) {
	const uint64_t base = 13300000000000ull;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	dataplane_ut_set_time_ns(env->ut, base);
	uint8_t own[4] = {0};
	uint16_t own_port = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_external_identity(
			env, client_addr, 6011, false, own, &own_port
		),
		"external identity"
	);
	uint8_t other[4] = {0};
	uint16_t other_port = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_external_identity(
			env, peer_addr, 6012, false, other, &other_port
		),
		"external identity"
	);

	// The client sends first: the peer holds no session towards it yet,
	// so that datagram is missed.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, client_addr, 6011, other, other_port, false, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(dropped, "the client's first datagram must be missed");

	// The peer sends towards the client's external identity: it arrives,
	// and leaves the peer with a session towards the client.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, peer_addr, 6012, own, own_port, false, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the peer's datagram must arrive");
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The client's port-unreachable error about the peer's datagram,
	// addressed to the peer's external address.
	uint64_t hairpinned = nat64s_stat(env, NAT64S_HAIRPINNED);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_error_quoting_datagram(
			env, client_addr, other, other_port, 6011, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "a hairpinned error must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "a hairpinned error must be translated back");
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv6_hdr *,
		out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, peer_addr, 16) == 0,
		"a hairpinned error must reach the client whose packet it is "
		"about"
	);
	uint8_t *icmp6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out), uint8_t *, out->transport_header.offset
	);
	TEST_ASSERT_EQUAL(
		icmp6[0], 1, "the error must stay a destination unreachable"
	);
	TEST_ASSERT_EQUAL(
		icmp6[1],
		4,
		"the error must come back port unreachable, ICMPv6's code for "
		"it"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_HAIRPINNED),
		hairpinned + 1,
		"a hairpinned error must be counted"
	);
	return TEST_SUCCESS;
}

// A client addressing its own external identity gets its own segments back
// through the hairpin, and none of them is an answer from a remote: the
// client's own SYN establishes nothing, and the session goes on aging as
// one the remote has not answered.
static int
test_own_segment_through_hairpin_establishes_nothing(struct nat64s_env *env) {
	env->config->timeouts.tcp_transitory = 30;
	env->config->timeouts.tcp_established = 300;

	const uint64_t base = 13400000000000ull;
	const uint64_t sec = 1000000000ull;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	dataplane_ut_set_time_ns(env->ut, base);
	uint8_t own[4] = {0};
	uint16_t own_port = 0;
	TEST_ASSERT_SUCCESS(
		nat64s_test_external_identity(
			env, client_addr, 6051, true, own, &own_port
		),
		"external identity"
	);

	// The client's SYN to its own external identity comes back to it.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, client_addr, 6051, own, own_port, true, &in
		),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "a hairpinned SYN must not be dropped");
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_ipv6_hdr *,
		out->network_header.offset
	);
	TEST_ASSERT(
		memcmp(ipv6->dst_addr, client_addr, 16) == 0,
		"a SYN to the client's own external identity must come back to "
		"it"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Forty seconds on, past the timeout of a session the remote has not
	// answered and short of the established one, the client's next segment
	// finds no session: its own SYN established nothing.
	dataplane_ut_set_time_ns(env->ut, base + 40 * sec);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_datagram(
			env, client_addr, 6051, own, own_port, true, &in
		),
		"build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped, "a client's own SYN must not establish its session"
	);

	env->config->timeouts.tcp_transitory = 300;
	env->config->timeouts.tcp_established = 300;
	return TEST_SUCCESS;
}

// The module's counters are registered by name, each under the id its slot
// holds: the counter tooling reads them as it reads any module's.
static int
test_counters_registered(struct nat64s_env *env) {
	struct counter_registry *registry =
		&env->config->cp_module.counter_registry;
	const struct counter *counters = ADDR_OF(&registry->names);
	// Each slot holds a registered counter named after the module. The
	// registry holds the ones every module has beside them.
	for (size_t slot = 0; slot < NAT64S_STAT_COUNT; ++slot) {
		uint64_t id = env->config->counter_ids[slot];
		TEST_ASSERT(
			id < registry->count,
			"every counter of the module must be registered"
		);
		TEST_ASSERT(
			strncmp(counters[id].name, "nat64s_", 7) == 0,
			"a counter of the module must be named after it"
		);
		TEST_ASSERT_EQUAL(
			counter_registry_lookup_index(
				registry, counters[id].name
			),
			id,
			"a counter must be found under its name"
		);
	}
	const struct {
		const char *name;
		enum nat64s_stat slot;
	} named[] = {
		{"nat64s_translated_v6_to_v4", NAT64S_TRANSLATED_V6_TO_V4},
		{"nat64s_translated_v4_to_v6", NAT64S_TRANSLATED_V4_TO_V6},
		{"nat64s_malformed", NAT64S_MALFORMED},
		{"nat64s_session_gone", NAT64S_SESSION_GONE},
	};
	for (size_t i = 0; i < sizeof(named) / sizeof(named[0]); ++i) {
		TEST_ASSERT_EQUAL(
			counter_registry_lookup_index(registry, named[i].name),
			env->config->counter_ids[named[i].slot],
			"a counter must be registered under its name"
		);
	}
	return TEST_SUCCESS;
}

// The largest timeout a knob represents reaches the session whole.
//
// One configured with it still answers half a second short of it, on
// every knob.
static int
test_largest_timeout_kept_whole(struct nat64s_env *env) {
	const struct nat64s_env_settings largest = {
		.port_lo = 1024,
		.port_hi = 4096,
		.timeouts =
			{.udp_timeout = 65535,
			 .icmp_timeout = 65535,
			 .tcp_established = 65535,
			 .tcp_transitory = 65535},
	};
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &largest), "reconfigure failed"
	);

	const uint64_t base = 26000000000000ull;
	const uint64_t sec = 1000000000ull;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	// Flow A is opened and answered with a SYN-ACK; flow B only opens.
	dataplane_ut_set_time_ns(env->ut, base);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2017, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the established flow's SYN must not be dropped");
	TEST_ASSERT_NOT_NULL(out, "the established flow's SYN must translate");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t established_port = rte_be_to_cpu_16(tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, established_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN-ACK must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2018, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped, "the unestablished flow's SYN must not be dropped"
	);
	TEST_ASSERT_NOT_NULL(
		out, "the unestablished flow's SYN must translate"
	);
	tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t unestablished_port = rte_be_to_cpu_16(tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Flow C is established, then both ends close it.
	struct nat64s_test_session closing = {0};
	TEST_ASSERT_SUCCESS(
		nat64s_establish_session(env, base, 2019, &closing), "establish"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base,
			&closing,
			true,
			RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the client's FIN must be translated"
	);
	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base,
			&closing,
			false,
			RTE_TCP_FIN_FLAG | RTE_TCP_ACK_FLAG
		) == 1,
		"the remote's FIN must be translated"
	);

	// A UDP session and an echo session go out as well.
	struct nat64s_test_session datagram = {0};
	TEST_ASSERT_SUCCESS(
		nat64s_open_udp(env, base, 2020, &datagram), "open"
	);
	uint16_t echoed = 0;
	TEST_ASSERT_SUCCESS(nat64s_open_echo(env, base, 2022, &echoed), "open");

	// Half a second short of the largest timeout, all five still answer.
	dataplane_ut_set_time_ns(env->ut, base + 65534 * sec + sec / 2);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, established_port, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"an established session must live for the largest timeout"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, unestablished_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"an unestablished session must live for the largest timeout"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT(
		nat64s_send_segment_at(
			env,
			base + 65534 * sec + sec / 2,
			&closing,
			false,
			RTE_TCP_ACK_FLAG
		) == 1,
		"a closed session must live for the largest transitory timeout"
	);

	TEST_ASSERT(
		nat64s_send_udp_at(
			env, base + 65534 * sec + sec / 2, &datagram, false
		) == 1,
		"a UDP session must live for the largest UDP timeout"
	);
	TEST_ASSERT(
		nat64s_send_echo_reply_at(
			env, base + 65534 * sec + sec / 2, echoed
		) == 1,
		"an echo session must live for the largest ICMP timeout"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// More prefixes than a config holds are refused by the module's API
// before anything of the current config is released: a packet scans the
// prefixes for its source and again for its destination, so their count
// is what bounds its cost.
static int
test_prefixes_above_the_maximum_refused(struct nat64s_env *env) {
	uint8_t many[NAT64S_PREFIX_MAX + 1][NAT64S_PREFIX_LEN];
	for (size_t idx = 0; idx < sizeof(many) / sizeof(many[0]); ++idx) {
		memcpy(many[idx], prefixes[0], NAT64S_PREFIX_LEN);
		many[idx][11] = (uint8_t)idx;
	}
	struct nat64s_module_update update =
		nat64s_env_update(&nat64s_suite_settings);
	update.prefixes = many[0];
	update.prefix_count = NAT64S_PREFIX_MAX + 1;

	yanet_error *err = NULL;
	TEST_ASSERT(
		nat64s_module_config_update(
			&env->config->cp_module, &update, &err
		) == -1,
		"an update with more prefixes than a config holds must be "
		"refused"
	);
	TEST_ASSERT_NOT_NULL(err, "the refusal must say why");
	TEST_ASSERT_EQUAL(
		yanet_error_kind(err),
		YANET_ERROR_INVALID_ARGUMENT,
		"the refusal must name an invalid argument"
	);
	yanet_error_free(err);
	TEST_ASSERT_EQUAL(
		env->config->prefixes.count,
		2,
		"a refused update must leave the config's prefixes as they were"
	);

	// As many as a config holds is the largest set accepted.
	update.prefix_count = NAT64S_PREFIX_MAX;
	err = NULL;
	TEST_ASSERT_SUCCESS(
		nat64s_module_config_update(
			&env->config->cp_module, &update, &err
		),
		"an update with as many prefixes as a config holds must be "
		"applied"
	);
	TEST_ASSERT_EQUAL(
		env->config->prefixes.count,
		NAT64S_PREFIX_MAX,
		"the largest set of prefixes must reach the config whole"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// Both halves of a session record when the session was created, apart
// from when each of them was last refreshed.
//
// A creation time of zero, or one that moves with a refresh, dates every
// session to the epoch or to its latest packet. A half that expired while
// the other lived is recreated by a packet of either side, and comes back
// with the session's creation time, not with that of its recreation.
static int
test_session_keeps_its_creation_time(struct nat64s_env *env) {
	const uint64_t base = 27000000000000ull;
	const uint64_t sec = 1000000000ull;
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	// The session opens at the base time: both halves are created and
	// refreshed at once.
	dataplane_ut_set_time_ns(env->ut, base);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2027, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t allocated_port = rte_be_to_cpu_16(tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	fwtable_t *lan =
		fwstate_map_nat64_object_lan_table(&env->map->cp_object);
	fwtable_t *wan =
		fwstate_map_nat64_object_wan_table(&env->map->cp_object);
	struct nat64state_lan_key lan_key = nat64s_test_lan_key(2027);
	struct nat64state_wan_key wan_key = nat64s_test_wan_key(allocated_port);
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_times(lan, base, &lan_key, base, base), "lan"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_times(wan, base, &wan_key, base, base), "wan"
	);

	// Ten seconds on, a packet of either side refreshes both halves. The
	// creation time stays where it was.
	dataplane_ut_set_time_ns(env->ut, base + 10 * sec);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2027, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the client's segment must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_times(
			lan, base + 10 * sec, &lan_key, base, base + 10 * sec
		),
		"lan after the client's segment"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_times(
			wan, base + 10 * sec, &wan_key, base, base + 10 * sec
		),
		"wan after the client's segment"
	);

	dataplane_ut_set_time_ns(env->ut, base + 20 * sec);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated_port, &in), "build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the remote's segment must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_times(
			lan, base + 20 * sec, &lan_key, base, base + 20 * sec
		),
		"lan after the remote's segment"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_times(
			wan, base + 20 * sec, &wan_key, base, base + 20 * sec
		),
		"wan after the remote's segment"
	);

	// The client's half is made to expire, while the remote's stands.
	TEST_ASSERT_SUCCESS(
		nat64s_test_expire_entry(lan, base + 20 * sec, &lan_key),
		"expire failed"
	);

	// Forty seconds on, the remote's segment finds the remote's half and
	// recreates the client's: with the session's creation time.
	dataplane_ut_set_time_ns(env->ut, base + 40 * sec);
	TEST_ASSERT(
		!nat64s_test_entry_live(lan, base + 40 * sec, &lan_key),
		"the client's half must be gone"
	);
	TEST_ASSERT(
		nat64s_test_entry_live(wan, base + 40 * sec, &wan_key),
		"the remote's half must stand"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated_port, &in), "build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the remote's segment must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_times(
			lan, base + 40 * sec, &lan_key, base, base + 40 * sec
		),
		"a half recreated by the remote must carry the creation time "
		"of "
		"its session"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_times(
			wan, base + 40 * sec, &wan_key, base, base + 40 * sec
		),
		"wan after the recreation"
	);

	// The client's half is made to expire once more, and this time it is
	// the client's own SYN that recreates it. The remote's half outlived
	// it, so the session keeps its creation time.
	TEST_ASSERT_SUCCESS(
		nat64s_test_expire_entry(lan, base + 40 * sec, &lan_key),
		"expire failed"
	);
	dataplane_ut_set_time_ns(env->ut, base + 45 * sec);
	TEST_ASSERT(
		!nat64s_test_entry_live(lan, base + 45 * sec, &lan_key),
		"the client's half must be gone"
	);
	TEST_ASSERT(
		nat64s_test_entry_live(wan, base + 45 * sec, &wan_key),
		"the remote's half must stand"
	);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2027, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the client's SYN must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_times(
			lan, base + 45 * sec, &lan_key, base, base + 45 * sec
		),
		"a half recreated by its own client must carry the creation "
		"time "
		"of its session"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_times(
			wan, base + 45 * sec, &wan_key, base, base + 45 * sec
		),
		"wan after the client's SYN"
	);
	return TEST_SUCCESS;
}

// Check that a translated packet is typed by the transport protocol it
// carries, which is how the stages after this module read it, and
// release it.
static int
nat64s_test_assert_typed_as_carried(struct packet *out) {
	TEST_ASSERT_NOT_NULL(out, "the packet must be translated");
	struct rte_mbuf *mbuf = packet_to_mbuf(out);
	uint8_t carried;
	if (out->network_header.type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
			mbuf, struct rte_ipv4_hdr *, out->network_header.offset
		);
		carried = ipv4->next_proto_id;
	} else {
		struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
			mbuf, struct rte_ipv6_hdr *, out->network_header.offset
		);
		carried = ipv6->proto;
	}
	TEST_ASSERT_EQUAL(
		out->transport_header.type,
		carried,
		"a translated packet must be typed by the protocol it carries"
	);
	rte_pktmbuf_free(mbuf);
	return TEST_SUCCESS;
}

// A translated packet is typed by the transport protocol it carries.
//
// The stages after this module read the transport type off the packet,
// not off its header: an echo or an error leaving as ICMP must not stay
// typed as ICMPv6, nor the other way round, or a rule written for one
// protocol is applied to the other. TCP keeps its number across the two
// families and is the control.
static int
test_translated_packet_typed_as_carried(struct nat64s_env *env) {
	dataplane_ut_set_time_ns(env->ut, 27100000000000ull);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	// A TCP session, both ways.
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2029, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t allocated_port = rte_be_to_cpu_16(tcp->src_port);
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_typed_as_carried(out), "tcp, outbound"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated_port, &in), "build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the reply must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_typed_as_carried(out), "tcp, inbound"
	);

	// An echo, both ways.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_echo(env, 2031, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the echo request must not be dropped");
	struct rte_icmp_hdr *icmp4 = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_icmp_hdr *,
		out->transport_header.offset
	);
	uint16_t translated_ident = rte_be_to_cpu_16(icmp4->icmp_ident);
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_typed_as_carried(out), "echo, outbound"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_echo_reply(env, translated_ident, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the echo reply must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_typed_as_carried(out), "echo, inbound"
	);

	// An error, both ways, about the segments of a live session.
	TEST_ASSERT_SUCCESS(nat64s_test_warm_session(env), "warm failed");
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_packet_too_big(env, CLIENT_PORT, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the client's error must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_typed_as_carried(out), "error, outbound"
	);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, env->allocated_port, &in),
		"build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the remote's error must not be dropped");
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_typed_as_carried(out), "error, inbound"
	);
	return TEST_SUCCESS;
}

// Point a built error's quoted packet at another remote: the quote must
// name the session the error is about.
static void
nat64s_test_quote_remote(struct packet *packet, const uint8_t remote[4]) {
	struct rte_ipv4_hdr *emb = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(packet),
		struct rte_ipv4_hdr *,
		packet->network_header.offset + sizeof(struct rte_ipv4_hdr) +
			sizeof(struct rte_icmp_hdr)
	);
	memcpy(&emb->dst_addr, remote, sizeof(uint32_t));
}

// An ICMPv4 error's own source is refused where no router sends an error
// from it: the translation embeds it under the session's prefix as the IPv6
// source the client sees.
//
// The blocks no unicast packet travels under are refused whatever the
// prefix, and a private address under the Well-Known Prefix alone (RFC
// 6052 3.1), the rule of the remote address of an outbound packet.
static int
test_error_from_unroutable_source_refused(struct nat64s_env *env) {
	static const uint8_t never_forwardable[4][4] = {
		{0, 0, 0, 0},
		{127, 0, 0, 1},
		{224, 0, 0, 1},
		{240, 0, 0, 1},
	};
	const uint8_t private_source[4] = {10, 1, 2, 3};
	const uint8_t public_source[4] = {8, 8, 8, 8};
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;

	// An error about a live session of the suite's prefixes.
	dataplane_ut_set_time_ns(env->ut, 27200000000000ull);
	TEST_ASSERT_SUCCESS(nat64s_test_warm_session(env), "warm failed");
	uint16_t allocated_port = env->allocated_port;

	for (size_t idx = 0; idx < 4; ++idx) {
		TEST_ASSERT_SUCCESS(
			nat64s_make_v4_frag_needed(env, allocated_port, &in),
			"build failed"
		);
		struct rte_ipv4_hdr *outer = rte_pktmbuf_mtod_offset(
			packet_to_mbuf(in),
			struct rte_ipv4_hdr *,
			in->network_header.offset
		);
		memcpy(&outer->src_addr, never_forwardable[idx], 4);
		uint64_t refused = nat64s_stat(env, NAT64S_NON_GLOBAL);
		TEST_ASSERT_SUCCESS(
			nat64s_run(env, in, &out, &dropped), "run failed"
		);
		TEST_ASSERT(
			dropped,
			"an error sourced from %u.%u.%u.%u must be refused",
			never_forwardable[idx][0],
			never_forwardable[idx][1],
			never_forwardable[idx][2],
			never_forwardable[idx][3]
		);
		TEST_ASSERT_EQUAL(
			nat64s_stat(env, NAT64S_NON_GLOBAL),
			refused + 1,
			"a refused source must be counted"
		);
	}

	// A private address stands under a network-specific prefix: an error
	// from it translates.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, allocated_port, &in),
		"build failed"
	);
	struct rte_ipv4_hdr *outer = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct rte_ipv4_hdr *,
		in->network_header.offset
	);
	memcpy(&outer->src_addr, private_source, 4);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"an error from a private address must translate under a "
		"network-specific prefix"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// Under the Well-Known Prefix a session is opened towards a global
	// remote, and an error about it from the private source is refused
	// where one from a global source translates.
	const struct nat64s_env_settings well_known = {
		.port_lo = 1024,
		.port_hi = 4096,
		.timeouts = NAT64S_TEST_TIMEOUTS,
		.well_known = true,
	};
	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &well_known), "reconfigure failed"
	);
	dataplane_ut_set_time_ns(env->ut, 27200000000000ull + 600000000000ull);
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn_to(env, CLIENT_PORT, public_source, &in),
		"build failed"
	);
	nat64s_test_under_well_known_prefix(in);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped, "the SYN under the Well-Known Prefix must translate"
	);
	TEST_ASSERT_NOT_NULL(
		out, "the SYN under the Well-Known Prefix must translate"
	);
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t well_known_port = rte_be_to_cpu_16(tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, well_known_port, &in),
		"build failed"
	);
	nat64s_test_quote_remote(in, public_source);
	outer = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct rte_ipv4_hdr *,
		in->network_header.offset
	);
	memcpy(&outer->src_addr, private_source, 4);
	uint64_t refused = nat64s_stat(env, NAT64S_NON_GLOBAL);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"an error from a private address must be refused under the "
		"Well-Known Prefix"
	);
	TEST_ASSERT_EQUAL(
		nat64s_stat(env, NAT64S_NON_GLOBAL),
		refused + 1,
		"a private source under the Well-Known Prefix must be counted"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_frag_needed(env, well_known_port, &in),
		"build failed"
	);
	nat64s_test_quote_remote(in, public_source);
	outer = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(in),
		struct rte_ipv4_hdr *,
		in->network_header.offset
	);
	memcpy(&outer->src_addr, public_source, 4);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		!dropped,
		"an error from a global address must translate under the "
		"Well-Known Prefix"
	);
	rte_pktmbuf_free(packet_to_mbuf(out));

	TEST_ASSERT_SUCCESS(
		nat64s_env_reconfigure(env, &nat64s_suite_settings),
		"restoring the suite's settings failed"
	);
	return TEST_SUCCESS;
}

// A repeated update of a module configuration replaces its session map
// link, releasing the one before.
//
// A link left from an earlier update would hold a map the configuration no
// longer names, busy for its next config, or missing once the module is
// published; one dropped without its room returned would hold that room
// for the life of the agent.
static int
test_module_update_replaces_map_link(struct nat64s_env *env) {
	yanet_error *err = NULL;
	struct cp_module *module =
		nat64s_module_config_create(env->agent, "link-test", &err);
	TEST_ASSERT_NOT_NULL(module, "create failed");
	struct nat64s_module_config *config =
		container_of(module, struct nat64s_module_config, cp_module);
	struct nat64s_module_update update =
		nat64s_env_update(&nat64s_suite_settings);

	update.map_name = "first";
	TEST_ASSERT_SUCCESS(
		nat64s_module_config_update(module, &update, &err),
		"the first update failed"
	);
	TEST_ASSERT_EQUAL(module->object_count, 1, "one update links one map");
	size_t linked = block_allocator_free_size(&env->agent->block_allocator);

	update.map_name = "second";
	TEST_ASSERT_SUCCESS(
		nat64s_module_config_update(module, &update, &err),
		"the second update failed"
	);
	TEST_ASSERT_EQUAL(
		module->object_count,
		1,
		"a repeated update must declare the latest map alone, %llu "
		"declared",
		(unsigned long long)module->object_count
	);
	const struct cp_module_object *objects = ADDR_OF(&module->objects);
	TEST_ASSERT(
		strncmp(objects[config->map_object_link_idx].name,
			"second",
			CP_OBJECT_NAME_LEN) == 0,
		"the link must name the latest map: %s",
		objects[config->map_object_link_idx].name
	);
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&env->agent->block_allocator),
		(long)linked,
		"a replaced link must return the room of the one before"
	);

	// Once more the first map, then none: the count and the room follow.
	update.map_name = "first";
	TEST_ASSERT_SUCCESS(
		nat64s_module_config_update(module, &update, &err),
		"the third update failed"
	);
	TEST_ASSERT_EQUAL(module->object_count, 1, "one map, one link");
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&env->agent->block_allocator),
		(long)linked,
		"a link named again takes no more room"
	);

	update.map_name = "";
	TEST_ASSERT_SUCCESS(
		nat64s_module_config_update(module, &update, &err),
		"the update without a map failed"
	);
	TEST_ASSERT_EQUAL(
		module->object_count,
		0,
		"an update without a map declares no link"
	);
	TEST_ASSERT(
		block_allocator_free_size(&env->agent->block_allocator) >
			linked,
		"a dropped link must return its room"
	);

	TEST_ASSERT_SUCCESS(
		nat64s_module_config_free(module, &err), "free failed"
	);
	return TEST_SUCCESS;
}

// A return packet's refresh of the client's half reads back a close of
// that half which its lookup missed, and the half ages as one both ends
// closed.
//
// A FIN lands in the client's half between the remote's lookup of its own
// half and the refresh that follows it, a state one worker cannot produce
// by interleaving, so it is latched by hand. Either the client's FIN sits
// in the client's half alone, and the remote's FIN closes the other half;
// or the remote's FIN sits in the client's half alone, the client's close
// standing in both halves, and a plain segment of the remote's carries
// the refresh. Either way the client's half then records both closes and
// ages on the transitory timeout. Otherwise it keeps the established
// timeout with both closes recorded, and the client's segments find a
// closed session for hours.
static int
latched_close_read_back(struct nat64s_env *env, bool remote_close_missed) {
	// Short transitory timeout, long established one.
	env->config->timeouts.tcp_transitory = 30;
	env->config->timeouts.tcp_established = 300;

	// Past the last deadline any scenario before left in the shared map,
	// the largest timeout after the latest refresh. The client's port lies
	// inside the window and names the external port of its session: a
	// flow of an earlier scenario, opened at a later instant on that
	// port, would still hold it here, a deadline being absolute wherever
	// the clock returns.
	const uint64_t base = 100000000000000ull;
	const uint64_t sec = 1000000000ull;
	dataplane_ut_set_time_ns(env->ut, base);
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2024, &in), "build failed");
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(out),
		struct rte_tcp_hdr *,
		out->transport_header.offset
	);
	uint16_t allocated_port = rte_be_to_cpu_16(tcp->src_port);
	rte_pktmbuf_free(packet_to_mbuf(out));

	// The remote answers: the session is established.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated_port, &in), "build failed"
	);
	nat64s_test_set_tcp_flags(in, RTE_TCP_SYN_FLAG | RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the remote's SYN-ACK must be translated");
	rte_pktmbuf_free(packet_to_mbuf(out));
	struct nat64state_lan_key lan_key = nat64s_test_lan_key(2024);
	struct nat64state_wan_key wan_key = nat64s_test_wan_key(allocated_port);
	fwtable_t *lan =
		fwstate_map_nat64_object_lan_table(&env->map->cp_object);
	fwtable_t *wan =
		fwstate_map_nat64_object_wan_table(&env->map->cp_object);

	// The FIN latched behind the remote's next lookup.
	if (remote_close_missed) {
		// The client's close stands in both halves, the remote's in
		// the client's half alone.
		TEST_ASSERT_SUCCESS(
			nat64s_test_latch_close(
				lan, base, &lan_key, true, true
			),
			"latch failed"
		);
		TEST_ASSERT_SUCCESS(
			nat64s_test_latch_close(
				wan, base, &wan_key, true, false
			),
			"latch failed"
		);
	} else {
		// The client's close in the client's half alone.
		TEST_ASSERT_SUCCESS(
			nat64s_test_latch_close(
				lan, base, &lan_key, true, false
			),
			"latch failed"
		);
	}

	// The remote's segment: a FIN to close the other half, or a plain
	// one when both closes are already latched.
	TEST_ASSERT_SUCCESS(
		nat64s_make_v4_reply(env, allocated_port, &in), "build failed"
	);
	uint8_t flags = RTE_TCP_ACK_FLAG;
	if (!remote_close_missed) {
		flags |= RTE_TCP_FIN_FLAG;
	}
	nat64s_test_set_tcp_flags(in, flags);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the remote's segment must be translated");
	rte_pktmbuf_free(packet_to_mbuf(out));
	TEST_ASSERT_SUCCESS(
		nat64s_test_assert_close(lan, base, &lan_key, true, true),
		"the client's half must record both closes"
	);

	// A minute on, past the transitory timeout, the client's half is
	// gone: it aged as one both ends closed, not as one established, so
	// the client's segment finds no session.
	dataplane_ut_set_time_ns(env->ut, base + 60 * sec);
	TEST_ASSERT_SUCCESS(nat64s_make_v6_syn(env, 2024, &in), "build failed");
	nat64s_test_set_tcp_flags(in, RTE_TCP_ACK_FLAG);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(
		dropped,
		"a client's half both ends closed must expire on the "
		"transitory "
		"timeout, whichever close its refresh's lookup missed"
	);

	// Restore the suite's timeouts.
	env->config->timeouts.tcp_transitory = 300;
	env->config->timeouts.tcp_established = 300;
	return TEST_SUCCESS;
}

// The client's FIN landed in the client's half behind the remote's
// lookup, and the remote's FIN closes the other half: see
// latched_close_read_back.
static int
test_latched_client_close_read_back_ends_the_established_lifetime(
	struct nat64s_env *env
) {
	return latched_close_read_back(env, false);
}

// The remote's FIN landed in the client's half behind its own next
// lookup, and a plain segment of the remote's refreshes that half: see
// latched_close_read_back.
static int
test_latched_remote_close_read_back_ends_the_established_lifetime(
	struct nat64s_env *env
) {
	return latched_close_read_back(env, true);
}

// The configuration lock held by a thread of its own: the lock records
// the thread that took it, so it is released where it was taken.
struct lock_holder {
	struct cp_config *cp_config;
	sem_t held;
	sem_t release;
};

static void *
hold_the_configuration_lock(void *arg) {
	struct lock_holder *holder = arg;
	cp_config_lock(holder->cp_config);
	sem_post(&holder->held);
	sem_wait(&holder->release);
	cp_config_unlock(holder->cp_config);
	return NULL;
}

// One page of sessions read by a thread of its own, so a scenario can
// tell whether the read waits.
struct session_reader {
	struct agent *agent;
	uint64_t now;
	int read;
	int done;
};

static void *
read_a_session_page(void *arg) {
	struct session_reader *reader = arg;
	struct nat64s_session sessions[8];
	int64_t next = 0;
	uint32_t limit = 0;
	reader->read = nat64s_module_config_sessions(
		reader->agent, "t0", 0, &limit, reader->now, 8, sessions, &next
	);
	__atomic_store_n(&reader->done, 1, __ATOMIC_RELEASE);
	return NULL;
}

// A page of sessions is read under the configuration lock: with another
// thread holding it the read waits, and reads whole once the lock is
// released.
//
// The lock is what keeps a layer of the map allocated under the read:
// every barrier a reclamation waits for takes it.
static int
test_sessions_page_waits_for_the_configuration_lock(struct nat64s_env *env) {
	// Past the last deadline any scenario before left in the shared map,
	// the largest timeout after the latest refresh, so the session
	// refreshed now is the one live session.
	dataplane_ut_set_time_ns(env->ut, 200000000000000ull);
	// One session for the page to find.
	struct packet *in = NULL;
	struct packet *out = NULL;
	bool dropped = false;
	TEST_ASSERT_SUCCESS(
		nat64s_make_v6_syn(env, CLIENT_PORT, &in), "build failed"
	);
	TEST_ASSERT_SUCCESS(nat64s_run(env, in, &out, &dropped), "run failed");
	TEST_ASSERT(!dropped, "the SYN must not be dropped");
	rte_pktmbuf_free(packet_to_mbuf(out));

	struct lock_holder holder = {
		.cp_config = ADDR_OF(&env->agent->cp_config),
	};
	TEST_ASSERT_EQUAL(sem_init(&holder.held, 0, 0), 0, "sem_init failed");
	TEST_ASSERT_EQUAL(
		sem_init(&holder.release, 0, 0), 0, "sem_init failed"
	);
	pthread_t holder_thread;
	TEST_ASSERT_EQUAL(
		pthread_create(
			&holder_thread,
			NULL,
			hold_the_configuration_lock,
			&holder
		),
		0,
		"the lock holder must start"
	);
	TEST_ASSERT_EQUAL(
		sem_wait(&holder.held), 0, "the lock holder must signal"
	);

	struct session_reader reader = {
		.agent = env->agent,
		.now = dataplane_ut_get_time_ns(env->ut),
	};
	pthread_t reader_thread;
	TEST_ASSERT_EQUAL(
		pthread_create(
			&reader_thread, NULL, read_a_session_page, &reader
		),
		0,
		"the reader must start"
	);
	// A read that took no lock would be over in microseconds.
	usleep(100000);
	TEST_ASSERT(
		__atomic_load_n(&reader.done, __ATOMIC_ACQUIRE) == 0,
		"the read must wait for the configuration lock"
	);

	TEST_ASSERT_EQUAL(sem_post(&holder.release), 0, "sem_post failed");
	TEST_ASSERT_EQUAL(
		pthread_join(holder_thread, NULL), 0, "the holder must end"
	);
	TEST_ASSERT_EQUAL(
		pthread_join(reader_thread, NULL), 0, "the reader must end"
	);
	TEST_ASSERT_EQUAL(
		reader.read,
		1,
		"the page must hold the session once the lock is released"
	);
	sem_destroy(&holder.held);
	sem_destroy(&holder.release);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	struct nat64s_env env;
	if (nat64s_env_init(&env, &nat64s_suite_settings) != TEST_SUCCESS) {
		return 1;
	}

	int res = test_outbound_creates_session(&env);
	if (res == TEST_SUCCESS) {
		res = test_return_uses_session(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_session_refreshes(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_unknown_tuple_dropped(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_icmp_echo_roundtrip(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_pmtud_error_translated(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_client_error_translated(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_error_unknown_tuple_dropped(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_external_identity_derives_from_client_endpoint(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_in_window_port_kept(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_established_latch(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_session_keeps_own_prefix(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_reverse_syn_establishes(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_half_close_keeps_established(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_full_close_goes_transitory(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_reset_parks_established_session(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_segment_after_reset_restores_lifetime(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_reset_leaves_unanswered_session_alone(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_syn_reopens_closed_session(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_session_survives_refresh_window(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_session_expires(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_udp_session_translates(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_client_ack_keeps_init_lifetime(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_remote_reset_does_not_establish(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_latched_wan_entry_holds_client_refresh(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_latched_lan_entry_holds_return_refresh(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_refused_return_packet_refreshes_nothing(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_return_traffic_keeps_lan_entry(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_echo_identifier_outside_window_round_trips(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_echo_on_taken_identifier_moves_whole_key(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_echo_probe_skips_identifiers_others_hold(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_echo_identifier_zero_round_trips(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_unsupported_icmp_type_takes_no_session(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_taken_tuple_moves_to_free_port(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_taken_top_port_wraps_to_window_start(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_default_window_ends_with_last_port(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_one_port_window_serves_the_parity_it_lacks(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_allocated_port_keeps_source_parity(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_taken_port_probes_within_source_parity(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_ipv6_mtu_above_carried_is_held_down(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_looped_error_dropped(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_hairpin_reaches_peer_with_session(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_hairpin_tcp_between_peers(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_hairpin_echo_returns_to_its_sender(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_hairpin_echo_reaches_the_peer_through_another_pool_address(
			&env
		);
	}
	if (res == TEST_SUCCESS) {
		res = test_hairpin_error_reaches_the_peer(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_own_segment_through_hairpin_establishes_nothing(&env
		);
	}
	if (res == TEST_SUCCESS) {
		res = test_client_error_quoting_options_refused(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_remote_error_quoting_ip_options_refused(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_error_addressed_elsewhere_dropped(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_truncated_syn_leaves_no_session(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_split_transport_header_refused(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_first_fragment_refused(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_own_wan_entry_keeps_its_port(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_second_prefix_moves_off_live_session(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_derived_port_collision_between_client_ports_moves(
			&env
		);
	}
	if (res == TEST_SUCCESS) {
		res = test_quoted_checksum_follows_the_tuple_rewrite(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_refused_translation_takes_no_session(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_exhausted_window_drops_new_flow(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_full_table_refuses_without_wedging(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_default_timeouts_follow_each_knob(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_well_known_prefix_refuses_non_global(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_unroutable_addresses_take_no_session(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_prefixes_above_the_maximum_refused(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_session_outlives_its_pool_address(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_legacy_fragmentation_needed_derives_mtu(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_counters_registered(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_largest_timeout_kept_whole(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_session_keeps_its_creation_time(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_translated_packet_typed_as_carried(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_error_from_unroutable_source_refused(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_module_update_replaces_map_link(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_latched_client_close_read_back_ends_the_established_lifetime(
			&env
		);
	}
	if (res == TEST_SUCCESS) {
		res = test_latched_remote_close_read_back_ends_the_established_lifetime(
			&env
		);
	}
	if (res == TEST_SUCCESS) {
		res = test_unpaired_wan_entry_does_not_outlive_its_moment(&env);
	}
	if (res == TEST_SUCCESS) {
		res = test_sessions_page_waits_for_the_configuration_lock(&env);
	}

	nat64s_env_fini(&env);
	return (res == TEST_SUCCESS) ? 0 : 1;
}
