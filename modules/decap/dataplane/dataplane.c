#include "dataplane.h"

#include "config.h"

#include <string.h>

#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/decap.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"

#include "rte_ether.h"
#include "rte_ip.h"

struct decap_module {
	struct module module;
};

// The roots of the module's trees a worker's lookups walk from, resolved
// once per generation into the context's private buffer.
struct decap_prepared {
	const struct lpm_page *prefixes4;
	const struct lpm_page *prefixes6;
};

static int
decap_handle_v4(const struct lpm_page *root, struct packet *packet) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);

	struct rte_ipv4_hdr *ipv4_hdr = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, packet->network_header.offset
	);
	if (ipv4_hdr->fragment_offset & rte_cpu_to_be_16(0x3FFF)) {
		return -1; // Fragmented packet
	}

	if (lpm4_lookup(root, (uint8_t *)&ipv4_hdr->dst_addr) !=
	    LPM_VALUE_INVALID) {
		return packet_decap(packet);
	}

	return 0;
}

static int
decap_handle_v6(const struct lpm_page *root, struct packet *packet) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);

	struct rte_ipv6_hdr *ipv6_hdr = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);
	if (ipv6_hdr->proto == IPPROTO_FRAGMENT) {
		return -1; // Fragmented packet
	}

	if (lpm_lookup(root, 16, (uint8_t *)&ipv6_hdr->dst_addr) !=
	    LPM_VALUE_INVALID) {
		packet->flow_label =
			rte_be_to_cpu_32(ipv6_hdr->vtc_flow) & 0x000FFFFF;
		return packet_decap(packet);
	}

	return 0;
}

void
decap_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;
	const struct decap_prepared *roots =
		(const struct decap_prepared *)module_ectx->abs_module_prepared;

	struct packet *packet;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		int result = 0;
		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			result = decap_handle_v4(roots->prefixes4, packet);
		} else if (packet->network_header.type ==
			   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
			result = decap_handle_v6(roots->prefixes6, packet);
		}
		if (result) {
			packet_front_drop(packet_front, packet);
		} else {
			packet_front_output(packet_front, packet);
		}
	}
}

// Resolves the roots of the module's trees into the context's private
// buffer, or refuses the generation with the errno of the first tree that
// does not resolve.
static int
decap_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	struct decap_module_config *config =
		container_of(cp_module, struct decap_module_config, cp_module);
	struct decap_prepared *roots =
		(struct decap_prepared *)module_ectx->abs_module_prepared;
	int rc = lpm_resolve(
		&cp_module->entity, &config->prefixes4, &roots->prefixes4
	);
	if (rc != 0) {
		return rc;
	}
	return lpm_resolve(
		&cp_module->entity, &config->prefixes6, &roots->prefixes6
	);
}

static void
decap_module_commit(struct dp_config *dp_config, struct cp_module *cp_module) {
	(void)dp_config;
	(void)cp_module;
}

struct module *
new_module_decap() {
	struct decap_module *module =
		(struct decap_module *)malloc(sizeof(struct decap_module));

	if (module == NULL) {
		return NULL;
	}

	// The loader copies every field of the returned descriptor, so
	// heap garbage must not survive in the ones this constructor
	// leaves unset.
	memset(module, 0, sizeof(*module));

	snprintf(
		module->module.name, sizeof(module->module.name), "%s", "decap"
	);
	module->module.handler = decap_handle_packets;
	module->module.commit_handler = decap_module_commit;
	module->module.commit_ectx_handler = decap_module_commit_ectx;
	module->module.prepared_size = sizeof(struct decap_prepared);

	return &module->module;
}
