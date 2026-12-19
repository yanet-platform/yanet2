#include "config.h"

#include <string.h>

#include <rte_ether.h>
#include <rte_ip.h>

#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/config/zone.h"

#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/dscp.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"

// The roots of the module's trees a worker's lookups walk from, resolved
// once per generation into the context's private buffer.
struct dscp_prepared {
	const struct lpm_page *source_lpm_v4;
	const struct lpm_page *source_lpm_v6;
	const struct lpm_page *destination_lpm_v4;
	const struct lpm_page *destination_lpm_v6;
};

static int
dscp_handle_v4(
	const struct dscp_module_config *config,
	const struct dscp_prepared *roots,
	struct packet *packet
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);

	struct rte_ipv4_hdr *header = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, packet->network_header.offset
	);

	if (config->has_source_prefixes &&
	    lpm4_lookup(roots->source_lpm_v4, (uint8_t *)&header->src_addr) ==
		    LPM_VALUE_INVALID) {
		return -1;
	}
	if (config->has_destination_prefixes &&
	    lpm4_lookup(
		    roots->destination_lpm_v4, (uint8_t *)&header->dst_addr
	    ) == LPM_VALUE_INVALID) {
		return -1;
	}
	return dscp_mark_v4(header, config->dscp);
}

static int
dscp_handle_v6(
	const struct dscp_module_config *config,
	const struct dscp_prepared *roots,
	struct packet *packet
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);

	struct rte_ipv6_hdr *header = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);

	if (config->has_source_prefixes &&
	    lpm_lookup(
		    roots->source_lpm_v6, 16, (uint8_t *)&header->src_addr
	    ) == LPM_VALUE_INVALID) {
		return -1;
	}
	if (config->has_destination_prefixes &&
	    lpm_lookup(
		    roots->destination_lpm_v6, 16, (uint8_t *)&header->dst_addr
	    ) == LPM_VALUE_INVALID) {
		return -1;
	}
	return dscp_mark_v6(header, config->dscp);
}

static inline int
dscp_handle(
	const struct dscp_module_config *config,
	const struct dscp_prepared *roots,
	struct packet *packet
) {
	uint16_t type = packet->network_header.type;
	int result = -1;
	if (type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		result = dscp_handle_v4(config, roots, packet);
	} else if (type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		result = dscp_handle_v6(config, roots, packet);
	}
	return result;
}

void
dscp_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;
	struct dscp_module_config *dscp_config = container_of(
		module_ectx->abs_cp_module, struct dscp_module_config, cp_module
	);
	const struct dscp_prepared *roots =
		(const struct dscp_prepared *)module_ectx->abs_module_prepared;

	if (dscp_config->dscp.flag != DSCP_MARK_NEVER &&
	    (dscp_config->has_source_prefixes ||
	     dscp_config->has_destination_prefixes)) {
		struct packet *packet;
		while ((packet = packet_list_pop(&packet_front->input)) != NULL
		) {
			dscp_handle(dscp_config, roots, packet);
			packet_front_output(packet_front, packet);
		}
	} else {
		packet_front_pass(packet_front);
	}

	return;
}

struct dscp_module {
	struct module module;
};

// Resolves the roots of the module's trees into the context's private
// buffer, or refuses the generation with the errno of the first tree that
// does not resolve.
static int
dscp_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	struct dscp_module_config *config =
		container_of(cp_module, struct dscp_module_config, cp_module);
	struct dscp_prepared *roots =
		(struct dscp_prepared *)module_ectx->abs_module_prepared;
	const struct {
		const struct lpm *tree;
		const struct lpm_page **root;
	} trees[] = {
		{&config->source_lpm_v4, &roots->source_lpm_v4},
		{&config->source_lpm_v6, &roots->source_lpm_v6},
		{&config->destination_lpm_v4, &roots->destination_lpm_v4},
		{&config->destination_lpm_v6, &roots->destination_lpm_v6},
	};
	for (size_t idx = 0; idx < sizeof(trees) / sizeof(trees[0]); ++idx) {
		int rc = lpm_resolve(
			&cp_module->entity, trees[idx].tree, trees[idx].root
		);
		if (rc != 0) {
			return rc;
		}
	}
	return 0;
}

static void
dscp_module_commit(struct dp_config *dp_config, struct cp_module *cp_module) {
	(void)dp_config;
	(void)cp_module;
}

struct module *
new_module_dscp() {
	struct dscp_module *module =
		(struct dscp_module *)malloc(sizeof(struct dscp_module));

	if (module == NULL) {
		return NULL;
	}

	// The loader copies every field of the returned descriptor, so
	// heap garbage must not survive in the ones this constructor
	// leaves unset.
	memset(module, 0, sizeof(*module));

	snprintf(
		module->module.name, sizeof(module->module.name), "%s", "dscp"
	);
	module->module.handler = dscp_handle_packets;
	module->module.commit_handler = dscp_module_commit;
	module->module.commit_ectx_handler = dscp_module_commit_ectx;
	module->module.prepared_size = sizeof(struct dscp_prepared);

	return &module->module;
}
