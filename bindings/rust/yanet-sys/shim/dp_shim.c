#include "dp_shim.h"

// The size tripwires every plugin compiles, so a plugin struct resized
// without a YANET_MODULE_ABI_VERSION bump fails this build too.
#include "lib/dataplane/config/plugin_abi_assert.h" // IWYU pragma: keep

#include "common/memory_address.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/vmap.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/decap.h"
#include "lib/dataplane/packet/encap.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/pipeline/schedule.h"

#include <errno.h>
#include <stdlib.h>
#include <string.h>

// The dataplane exports its mapping registry to the plugins it loads. A host
// that does not, such as a host test, leaves the reference null.
#pragma weak dp_vmap_resolve

// Copies the name into a zeroed field, one byte short of the field at most,
// so the field keeps its terminator and the zeros after it.
static void
yanet_sys_dp_type_name(char *field, size_t size, const char *name, size_t len) {
	memcpy(field, name, len < size - 1 ? len : size - 1);
}

struct module *
yanet_sys_dp_module_new(
	const char *name,
	size_t name_len,
	module_handler handler,
	module_commit_ectx_handler commit_ectx_handler,
	uint64_t prepared_size
) {
	struct module *module = calloc(1, sizeof(*module));
	if (module == NULL) {
		return NULL;
	}
	yanet_sys_dp_type_name(
		module->name, sizeof(module->name), name, name_len
	);
	module->handler = handler;
	module->commit_ectx_handler = commit_ectx_handler;
	module->prepared_size = prepared_size;
	return module;
}

struct object *
yanet_sys_dp_object_new(
	const char *name,
	size_t name_len,
	object_commit_ectx_handler commit_ectx_handler,
	uint64_t prepared_size
) {
	struct object *object = calloc(1, sizeof(*object));
	if (object == NULL) {
		return NULL;
	}
	yanet_sys_dp_type_name(
		object->name, sizeof(object->name), name, name_len
	);
	object->commit_ectx_handler = commit_ectx_handler;
	object->prepared_size = prepared_size;
	return object;
}

uint64_t
yanet_sys_dp_module_worker_idx(struct module_ectx *module_ectx) {
	struct config_gen_ectx *own = module_ectx->abs_config_gen_ectx;
	if (own == NULL) {
		return YANET_SYS_DP_WORKER_IDX_NONE;
	}
	struct cp_config_gen *config_gen = ADDR_OF(&own->cp_config_gen);
	if (config_gen == NULL) {
		return YANET_SYS_DP_WORKER_IDX_NONE;
	}
	for (uint64_t idx = 0; idx < config_gen->config_gen_ectx_count; ++idx) {
		if (cp_config_gen_worker_ectx(config_gen, idx) == own) {
			return idx;
		}
	}
	return YANET_SYS_DP_WORKER_IDX_NONE;
}

// dp_vmap_resolve in the given dataplane, which may be NULL for a context
// that names none, or -ENOSYS with NULL and 0 stored when the host does not
// export it.
static int
yanet_sys_dp_vmap_resolve(
	struct dp_config *dp_config,
	const struct shm_vmap_desc *desc,
	void **base,
	uint64_t *bytes
) {
	*base = NULL;
	*bytes = 0;
	if (dp_vmap_resolve == NULL) {
		return -ENOSYS;
	}
	return dp_vmap_resolve(dp_config, desc, base, bytes);
}

int
yanet_sys_dp_module_vmap_resolve(
	struct module_ectx *module_ectx,
	const struct shm_vmap_desc *desc,
	void **base,
	uint64_t *bytes
) {
	struct dp_config *dp_config = NULL;
	struct config_gen_ectx *own = module_ectx->abs_config_gen_ectx;
	struct cp_config_gen *config_gen =
		own != NULL ? ADDR_OF(&own->cp_config_gen) : NULL;
	if (config_gen != NULL) {
		dp_config = ADDR_OF(&config_gen->dp_config);
	}
	return yanet_sys_dp_vmap_resolve(dp_config, desc, base, bytes);
}

int
yanet_sys_dp_object_vmap_resolve(
	struct object_ectx *object_ectx,
	const struct shm_vmap_desc *desc,
	void **base,
	uint64_t *bytes
) {
	struct dp_config *dp_config = NULL;
	struct cp_object *cp_object = object_ectx->abs_cp_object;
	struct agent *agent =
		cp_object != NULL ? ADDR_OF(&cp_object->entity.agent) : NULL;
	if (agent != NULL) {
		dp_config = ADDR_OF(&agent->dp_config);
	}
	return yanet_sys_dp_vmap_resolve(dp_config, desc, base, bytes);
}

struct yanet_sys_dp_port_view
yanet_sys_dp_physical_port(
	struct module_ectx *module_ectx,
	const struct dp_worker *worker,
	uint16_t device
) {
	const struct config_gen_ectx *gen = module_ectx->abs_config_gen_ectx;
	if (gen == NULL || device == UINT16_MAX ||
	    device >= gen->device_count || gen->abs_egress_backing == NULL) {
		return (struct yanet_sys_dp_port_view){.slot = UINT16_MAX};
	}
	uint16_t backing = gen->abs_egress_backing[device];
	if (backing == UINT16_MAX) {
		return (struct yanet_sys_dp_port_view){.slot = UINT16_MAX};
	}
	struct cp_config_gen *cp_gen = ADDR_OF(&gen->cp_config_gen);
	if (cp_gen == NULL) {
		return (struct yanet_sys_dp_port_view){.slot = UINT16_MAX};
	}
	struct dp_config *config = ADDR_OF(&cp_gen->dp_config);
	if (config == NULL || backing >= config->dp_topology.device_count) {
		return (struct yanet_sys_dp_port_view){.slot = UINT16_MAX};
	}
	const struct dp_port *ports = ADDR_OF(&config->dp_topology.devices);
	const struct dp_port *port = &ports[backing];
	struct yanet_sys_dp_port_view view = {
		.assignments = ADDR_OF(&worker->assignments),
		.rss_queue_count = port->rss_queue_count,
		.assignment_count = worker->assignment_count,
		.rss_key_len = port->rss_key_len,
		.rss_reta_size = port->rss_reta_size,
		.slot = backing,
	};
	if (port->rss_valid) {
		view.rss_key = ADDR_OF(&port->rss_key);
		view.rss_reta = ADDR_OF(&port->rss_reta);
	}
	return view;
}

void
yanet_sys_dp_redirect(
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	struct module_device_target *target,
	int to_input,
	struct packet *packet
) {
	if (to_input) {
		module_ectx_route_input(
			module_ectx,
			packet_front,
			target->abs_input_entry,
			packet
		);
	} else {
		module_ectx_route_output(
			module_ectx,
			packet_front,
			target->abs_output_entry,
			packet
		);
	}
}

void
yanet_sys_dp_arm(struct module_ectx *module_ectx, uint64_t deadline_ns) {
	struct device_entry_ectx *entry_ectx =
		module_ectx_current_entry(module_ectx);
	if (entry_ectx == NULL) {
		return;
	}
	device_entry_ectx_arm(
		module_ectx->abs_config_gen_ectx, entry_ectx, deadline_ns
	);
}

char *
yanet_sys_dp_headroom_prepend(struct rte_mbuf *mbuf, uint16_t len) {
	return packet_headroom_prepend(mbuf, len);
}

void
yanet_sys_dp_front_pass(struct packet_front *packet_front) {
	packet_front_pass(packet_front);
}

int
yanet_sys_dp_parse(struct packet *packet) {
	return parse_packet(packet);
}

// The Rust `OuterDscp` carries these values.
_Static_assert(
	DSCP_MARK_NEVER == 0 && DSCP_MARK_ALWAYS == 2,
	"DSCP_MARK_* values changed"
);

int
yanet_sys_dp_ip4_encap(
	struct packet *packet,
	const uint8_t *dst,
	const uint8_t *src,
	uint8_t dscp_flag
) {
	return packet_ip4_encap(packet, dst, src, dscp_flag);
}

int
yanet_sys_dp_ip6_encap(
	struct packet *packet,
	const uint8_t *dst,
	const uint8_t *src,
	uint8_t dscp_flag
) {
	return packet_ip6_encap(packet, dst, src, dscp_flag);
}

int
yanet_sys_dp_mpls_encap(
	struct packet *packet,
	uint32_t label,
	uint8_t tc,
	uint8_t bottom,
	uint8_t ttl
) {
	return packet_mpls_encap(packet, label, tc, bottom, ttl);
}

int
yanet_sys_dp_ip4_encap_udp(
	struct packet *packet,
	const uint8_t *src,
	const uint8_t *dst,
	uint16_t src_port,
	uint16_t dst_port
) {
	const uint8_t ports[4] = {
		src_port >> 8, src_port & 0xff, dst_port >> 8, dst_port & 0xff
	};
	return packet_ip4_encap_udp(packet, src, dst, ports, ports + 2);
}

int
yanet_sys_dp_ip6_encap_udp(
	struct packet *packet,
	const uint8_t *src,
	const uint8_t *dst,
	uint16_t src_port,
	uint16_t dst_port
) {
	const uint8_t ports[4] = {
		src_port >> 8, src_port & 0xff, dst_port >> 8, dst_port & 0xff
	};
	return packet_ip6_encap_udp(packet, src, dst, ports, ports + 2);
}

int
yanet_sys_dp_decap(struct packet *packet) {
	return packet_decap(packet);
}
