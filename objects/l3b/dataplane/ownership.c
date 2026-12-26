#include "ownership.h"

#include <errno.h>
#include <netinet/in.h>
#include <stdlib.h>
#include <string.h>

#include "clock.h"
#include "common/container_of.h"
#include "common/strutils.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/object/object.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/l3state/lookup.h"
#include "modules/l3b/dataplane/config.h"
#include "modules/l3b/dataplane/session_table.h"
#include "modules/l3b/dataplane/virtual_service.h"

struct entry {
	struct l3b_virtual_service_object *object;
	uint32_t module;
	uint32_t rule;
	uint8_t incarnation[32];
	uint8_t address[16];
	uint8_t family;
	uint8_t protocol;
	uint16_t port;
	bool port_present;
};

struct ownership {
	struct entry *entries;
	size_t count;
	bool prepared;
};

static struct ownership *
ownership_get(const struct module_ectx *source) {
	if (!source->object_link_count || !source->abs_object_links) {
		return NULL;
	}
	struct object_ectx *ctx =
		source->abs_object_links[source->object_link_count - 1]
			.abs_object_ectx;
	if (!ctx || !ctx->abs_cp_object ||
	    strcmp(ctx->abs_cp_object->type, "l3b_ownership") ||
	    strcmp(ctx->abs_cp_object->name, "reverse")) {
		return NULL;
	}
	return ctx->abs_object_prepared;
}

static void
ownership_release(struct object_ectx *ctx, struct cp_object *object) {
	(void)object;
	struct ownership *lookup = ctx->abs_object_prepared;
	free(lookup->entries);
	*lookup = (struct ownership){0};
}

struct object *
new_object_l3b_ownership(void) {
	struct object *object = calloc(1, sizeof(*object));
	if (object) {
		strtcpy(object->name, "l3b_ownership", sizeof(object->name));
		object->prepared_size = sizeof(struct ownership);
		object->release_ectx_handler = ownership_release;
	}
	return object;
}

// Object contexts resolve first. The first distributor on this worker
// snapshots the generation, including modules absent from all chains.
int
l3b_prepare_ownership(struct module_ectx *source, struct cp_module *module) {
	(void)module;
	struct ownership *lookup = ownership_get(source);
	if (!lookup || lookup->prepared) {
		return 0;
	}
	struct cp_config_gen *gen =
		ADDR_OF(&source->abs_config_gen_ectx->cp_config_gen);
	uint64_t count = cp_module_registry_size(&gen->module_registry);
	for (uint64_t i = 0; i < count; i++) {
		struct cp_module *item = cp_config_gen_get_module(gen, i);
		if (!item || strcmp(item->type, "l3b")) {
			continue;
		}
		struct cp_module_object *links = ADDR_OF(&item->objects);
		if (!links || !item->object_count ||
		    strcmp(links[item->object_count - 1].type,
			   "l3b_ownership") ||
		    strcmp(links[item->object_count - 1].name, "reverse")) {
			continue;
		}
		struct module_config *config =
			container_of(item, struct module_config, cp_module);
		uint32_t rules = config->destination_filter_rule_count;
		const struct l3b_binding *bindings = ADDR_OF(&config->bindings);
		const struct l3b_echo_group *groups =
			ADDR_OF(&config->echo_groups);
		const uint64_t *indices = ADDR_OF(&config->rule_object_links);
		size_t slots = rules ? rules : 1;
		if ((rules && (!bindings || !groups || !indices)) ||
		    i > UINT32_MAX ||
		    slots > SIZE_MAX / sizeof(struct entry) - lookup->count) {
			return -EINVAL;
		}
		struct entry *entries =
			realloc(lookup->entries,
				(lookup->count + slots) * sizeof(*entries));
		if (!entries) {
			return -ENOMEM;
		}
		lookup->entries = entries;
		if (!rules) {
			struct entry *empty = entries + lookup->count++;
			*empty = (struct entry){.module = i};
			memcpy(empty->incarnation,
			       config->incarnation,
			       sizeof(empty->incarnation));
		}
		for (uint32_t j = 0; j < rules; j++) {
			const struct l3b_binding *binding = bindings + j;
			if (binding->group >= config->echo_group_count ||
			    indices[j] >= item->object_count) {
				return -EINVAL;
			}
			const struct l3b_echo_group *group =
				groups + binding->group;
			struct cp_module_object *link = links + indices[j];
			if (strcmp(link->type,
				   L3B_VIRTUAL_SERVICE_OBJECT_TYPE)) {
				return -EINVAL;
			}
			struct cp_object *service = cp_config_gen_lookup_object(
				gen, link->type, link->name
			);
			if (!service) {
				return -EINVAL;
			}
			struct entry *entry = entries + lookup->count++;
			*entry = (struct entry){
				.object = container_of(
					service,
					struct l3b_virtual_service_object,
					cp_object
				),
				.module = i,
				.rule = j,
				.family = group->family,
				.protocol = binding->protocol,
				.port = binding->port,
				.port_present = binding->port_present,
			};
			memcpy(entry->address,
			       group->address,
			       sizeof(entry->address));
			memcpy(entry->incarnation,
			       config->incarnation,
			       sizeof(entry->incarnation));
		}
	}
	lookup->prepared = true;
	return 0;
}

bool
l3b_distribution_ready(const struct module_ectx *source) {
	const struct ownership *lookup = ownership_get(source);
	return lookup && lookup->prepared && lookup->count;
}

// Release both locks before delivery. Only the ownership verdict escapes.
static enum l3b_distribution
l3b_query_owner(struct virtual_service *service, const struct l3s_key *key) {
	struct l3b_session_table_object *table =
		ADDR_OF(&service->session_table);
	struct l3s_write read __attribute__((cleanup(l3s_release))) = {0};
	uint64_t now;
	if (!table || !l3s_begin(&table->table, key, &read) ||
	    !l3b_now_ms(&now)) {
		return L3B_INDETERMINATE;
	}
	const struct l3s_value *pin = l3s_discover(&read, now);
	if (read.previous && (read.previous->sequence & 1)) {
		return L3B_INDETERMINATE;
	}
	return pin ? L3B_OWNED : L3B_NOT_OWNED;
}

enum l3b_distribution
l3b_distribute_error(
	struct module_ectx *source,
	struct packet *packet,
	const struct l3b_quote *quote
) {
	if (!l3b_distribution_ready(source)) {
		return L3B_UNPROVABLE;
	}
	const struct ownership *lookup = ownership_get(source);
	const struct entry *match = NULL;
	size_t width = quote->family == 4 ? 4 : 16;
	bool current = false;
	for (size_t i = 0; i < lookup->count; i++) {
		const struct entry *entry = &lookup->entries[i];
		if (memcmp(entry->incarnation, quote->module_incarnation, 32)) {
			continue;
		}
		current = true;
		if (!entry->object || entry->family != quote->family ||
		    memcmp(entry->address, quote->vip, width) ||
		    (entry->protocol && entry->protocol != quote->protocol) ||
		    (entry->port_present && entry->port != quote->service_port
		    )) {
			continue;
		}
		if (match) {
			return L3B_AMBIGUOUS;
		}
		match = entry;
	}
	if (!match) {
		return current ? L3B_ABSENT : L3B_STALE;
	}
	struct virtual_service *service = &match->object->virtual_service;
	struct l3b_virtual_service_object *object = container_of(
		service, struct l3b_virtual_service_object, virtual_service
	);
	if (memcmp(object->incarnation, quote->vs_incarnation, 32)) {
		return L3B_STALE;
	}
	struct l3s_key key = {
		.family = quote->family, .transport = quote->protocol
	};
	memcpy(key.src_addr, quote->client, width);
	memcpy(key.dst_addr, quote->vip, width);
	if (!(service->flags & L3B_FLAG_PURE_L3)) {
		key.ports_present = 1;
		key.src_port = quote->client_port;
		key.dst_port = quote->service_port;
	}
	enum l3b_distribution ownership = l3b_query_owner(service, &key);
	if (ownership != L3B_OWNED) {
		return ownership;
	}
	struct reverse_handoff *proof = (void *)(packet + 1);
	if (packet_data_offset(packet) <
	    sizeof(*packet) + offsetof(struct reverse_handoff, client) +
		    width) {
		return L3B_UNPROVABLE;
	}
	proof->module = match->module;
	proof->rule = match->rule;
	proof->client_port = key.src_port;
	proof->service_port = key.dst_port;
	memcpy(proof->client, key.src_addr, width);
	packet->flags |=
		1u << (key.transport == IPPROTO_TCP ? PACKET_FLAG_REVERSE_TCP
						    : PACKET_FLAG_REVERSE_UDP);
	return L3B_OWNED;
}
