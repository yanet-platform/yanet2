#include "dataplane.h"
#include "config.h"

#include <rte_ether.h>

#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "dataplane/worker.h"
#include "lib/controlplane/config/econtext.h"
#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/time/clock.h"
#include "lib/dataplane/worker/worker.h"
#include "lib/fwstate/lookup.h"
#include "lib/fwstate/stash.h"
#include "lib/fwstate/stash_ectx.h"
#include "lib/fwstate/sync.h"
#include "lib/logging/log.h"
#include "objects/fwstate/api/fwstate_map_v4_object.h"
#include "objects/fwstate/api/fwstate_map_v6_object.h"

#include "filter_lookup.h"
#include "graph.h"
#include "graph_config.h"

struct acl_module {
	struct module module;
};

// Link of a packet with no state family: no table and no stash.
static const struct fwstate_map_link acl_no_state = {0};

// Append a sync record for an allowed packet to the executing worker's
// stash slot of the family map.
//
// Nothing is written without a linked map. A full slot discards the record
// and counts the overflow; the verdict does not depend on either outcome.
static inline void
acl_stash_sync_record(
	struct dp_worker *dp_worker,
	struct acl_prepared *prepared,
	const struct fwstate_stash_link *stash,
	const struct packet *packet,
	enum sync_packet_direction direction
) {
	if (stash->slot == NULL) {
		return;
	}

	struct fwstate_stash_slot *slot = stash->slot;
	fwstate_stash_slot_sync_round(slot, *dp_worker->iterations);
	struct fwstate_sync_record *record =
		fwstate_stash_slot_next(slot, stash->records, stash->capacity);
	if (record == NULL) {
		prepared->sync_overflow_cnt[0] += 1;
		return;
	}
	if (fwstate_fill_sync_record(packet, direction, record) != 0) {
		return;
	}
	fwstate_stash_slot_commit(slot);

	prepared->sync_cnt[0] += 1;
	prepared->sync_cnt[1] += sizeof(struct fw_state_sync_frame);
}

/*
 * The state link of a packet by its address family: the linked map of the
 * family, an empty link for a non-IP packet.
 */
static inline const struct fwstate_map_link *
acl_family_state(const struct acl_prepared *prepared, uint8_t family) {
	switch (family) {
	case ACL_FAMILY_IPV4:
		return &prepared->fw4;
	case ACL_FAMILY_IPV6:
		return &prepared->fw6;
	default:
		return &acl_no_state;
	}
}

enum acl_lookup_kind {
	ACL_LOOKUP_RFC,
	ACL_LOOKUP_DAG,
	ACL_LOOKUP_LANES,
};

// Each handler specializes the batch loop at compile time. The context
// selects the handler once, before it reaches any worker.
static inline __attribute__((always_inline)) void
acl_handle(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	enum acl_lookup_kind kind
) {
	struct acl_module_config *acl_config = container_of(
		module_ectx->abs_cp_module, struct acl_module_config, cp_module
	);

	// Everything the burst loop needs that does not depend on the
	// packets themselves — the module counters, the per-rule counter
	// handle array, the linked state tables and the classes of the
	// device of the context — is derived per worker by the
	// execution-context commit handler.
	struct acl_prepared *prepared = module_ectx->abs_module_prepared;

	// Time in nanoseconds is sufficient for keeping state up to 500 years
	uint64_t now = dp_worker->current_time;

	/*
	 * The burst is processed batch by batch: each batch is classified,
	 * then its verdict places exactly the packets the classification
	 * covered, and the remainder of the input list stays listed for the
	 * next batch.
	 *
	 * The scratch holds one batch: the packets with the rule each family
	 * filter resolves for them, the batches of the two address families
	 * and the batch of the protocol path in progress.
	 */
	struct packet *packets[ACL_HANDLE_MAX_BATCH];
	uint32_t rules[ACL_HANDLE_MAX_BATCH];
	uint8_t family_of[ACL_HANDLE_MAX_BATCH];
	struct acl_family_batch ip4;
	struct acl_family_batch ip6;
	struct acl_path_batch paths;

	struct packet *packet;
	uint32_t count;
	while ((count = packet_front_dequeue_input(
			packet_front, packets, ACL_HANDLE_MAX_BATCH
		)) != 0) {
		// Every packet of the batch lands in the batch of its address
		// family with the protocol path it takes there, and starts as
		// matched by no rule of the family filters.
		ip4.count = 0;
		ip6.count = 0;
		for (uint32_t idx = 0; idx < count; ++idx) {
			packet = packets[idx];
			rules[idx] = CLASSIFY_RULE_INVALID;

			// The ICMP protocol of the family of the packet: its
			// ICMP path reads that protocol's type alone.
			uint8_t icmp_proto = 0;
			struct acl_family_batch *family = NULL;
			if (packet->network_header.type ==
			    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
				family_of[idx] = ACL_FAMILY_IPV4;
				family = &ip4;
				icmp_proto = IPPROTO_ICMP;
			} else if (packet->network_header.type ==
				   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
				family_of[idx] = ACL_FAMILY_IPV6;
				family = &ip6;
				icmp_proto = IPPROTO_ICMPV6;
			} else {
				family_of[idx] = ACL_FAMILY_NONE;
			}

			if (family == NULL) {
				continue;
			}
			family->packets[family->count] = packet;
			family->at[family->count] = idx;
			family->path[family->count] =
				acl_packet_path(packet, icmp_proto);
			++family->count;
		}

		// Each family looks up the addresses once per batch. The table
		// paths share the resulting core classes across protocols.
		if (ip4.count != 0 && kind == ACL_LOOKUP_LANES) {
			acl_lookup_addresses4(prepared, &ip4);
			acl_classify_lanes(
				&prepared->lanes4,
				&acl_config->classifier_core4.ipproto_attr,
				&acl_config->classifier_ports4,
				&ip4,
				rules
			);
		} else if (ip4.count != 0 && kind == ACL_LOOKUP_DAG) {
			acl_lookup_addresses4(prepared, &ip4);
			acl_classify_graph(
				&prepared->graph4,
				&acl_config->classifier_core4.ipproto_attr,
				&acl_config->classifier_ports4,
				&ip4,
				rules
			);
		} else if (ip4.count != 0) {
			acl_classify_core4(
				&acl_config->classifier_core4, prepared, &ip4
			);
			acl_classify_plain(
				&acl_config->classifier_plain4,
				&prepared->rows4,
				prepared->frag4_classes,
				&ip4,
				rules
			);
			acl_classify_tcp(
				&acl_config->classifier_ports4,
				&acl_config->classifier_tcp4,
				&prepared->rows4,
				&ip4,
				&paths,
				rules
			);
			acl_classify_udp(
				&acl_config->classifier_ports4,
				&prepared->rows4,
				&acl_config->filter_ip4_udp.vac_rule_map,
				&ip4,
				&paths,
				rules
			);
			acl_classify_icmp(
				&acl_config->classifier_icmp4,
				&prepared->rows4,
				&ip4,
				&paths,
				rules
			);
		}

		if (ip6.count != 0 && kind == ACL_LOOKUP_LANES) {
			acl_lookup_addresses6(prepared, &ip6);
			acl_classify_lanes(
				&prepared->lanes6,
				&acl_config->classifier_core6.ipproto_attr,
				&acl_config->classifier_ports6,
				&ip6,
				rules
			);
		} else if (ip6.count != 0 && kind == ACL_LOOKUP_DAG) {
			acl_lookup_addresses6(prepared, &ip6);
			acl_classify_graph(
				&prepared->graph6,
				&acl_config->classifier_core6.ipproto_attr,
				&acl_config->classifier_ports6,
				&ip6,
				rules
			);
		} else if (ip6.count != 0) {
			acl_classify_core6(
				&acl_config->classifier_core6, prepared, &ip6
			);
			acl_classify_plain(
				&acl_config->classifier_plain6,
				&prepared->rows6,
				prepared->frag6_classes,
				&ip6,
				rules
			);
			acl_classify_tcp(
				&acl_config->classifier_ports6,
				&acl_config->classifier_tcp6,
				&prepared->rows6,
				&ip6,
				&paths,
				rules
			);
			acl_classify_udp(
				&acl_config->classifier_ports6,
				&prepared->rows6,
				&acl_config->filter_ip6_udp.vac_rule_map,
				&ip6,
				&paths,
				rules
			);
			acl_classify_icmp(
				&acl_config->classifier_icmp6,
				&prepared->rows6,
				&ip6,
				&paths,
				rules
			);
		}

		for (uint32_t idx = 0; idx < count; ++idx) {
			packet = packets[idx];
			struct acl_target *target = NULL;

			// The action resolves to the first matching rule across
			// the l2 filter and the family filters of the packet.
			//
			// A rule without networks matches every packet of its
			// devices regardless of the protocol family, so its
			// rule is one for the whole context. Every family
			// filter left the first rule of its own projection in
			// the slot of the packet, so the first match is the
			// smallest of them.
			uint32_t action = rules[idx];
			if (prepared->l2_rule < action) {
				action = prepared->l2_rule;
			}

			if (action != CLASSIFY_RULE_INVALID) {
				target = acl_config->abs_targets + action;
			}

			const uint64_t pkt_len = packet_data_len(packet);

			if (target != NULL) {
				enum sync_packet_direction push_sync_packet =
					SYNC_NONE;
				bool allow = false;

				for (uint64_t action_idx = 0;
				     action_idx < target->action_count;
				     ++action_idx) {
					switch (target->actions[action_idx]) {
					case ACTION_ALLOW: {
						allow = true;
						goto apply;
					}
					case ACTION_DENY: {
						goto apply;
					}
					case ACTION_COUNT: {
						uint64_t *counters = counter_handle_get_value(
							ADDR_OF_NONNULL(
								prepared->rules_handles +
								target->counter_id
							)
						);
						counters[0] += 1;
						counters[1] += pkt_len;

						break;
					}
					case ACTION_CREATE_STATE: {
						// A non-initial fragment has
						// no transport header to
						// derive the state from;
						// creation waits for the
						// fragment carrying the
						// header.
						if (packet_transport_header_available(
							    packet
						    )) {
							push_sync_packet =
								SYNC_INGRESS;
						}
						break;
					}
					case ACTION_CHECK_STATE: {
						// A NULL table (non-IP
						// packet, or a family with
						// no link) simply reports
						// no state.
						bool state_found =
							fwstate_check_state_table(
								acl_family_state(
									prepared,
									family_of
										[idx]
								)
									->table,
								packet,
								now,
								&push_sync_packet
							);
						if (state_found) {
							allow = true;
							prepared->check_pass_cnt
								[0] += 1;
							goto apply;
						} else {
							prepared->check_miss_cnt
								[0] += 1;
						}
						break;
					}
					case ACTION_LOG: {
						break;
					}
					default: {
						prepared->invalid_cnt[0] += 1;
						allow = false;
						goto apply;
					}
					}
				}

				/*
				 * There is no terminting action - the packet is
				 * going to be dropped.
				 */
				prepared->non_term_cnt[0] += 1;

			apply:

				if (!allow) {
					prepared->deny_cnt[0] += 1;
					packet_front_drop(packet_front, packet);
					continue;
				}

				/*
				 * Pass counter is increased in case of
				 * successful state checking what is ok as this
				 * implies a packet allowing.
				 */
				prepared->allow_cnt[0] += 1;
				packet_front_output(packet_front, packet);

				if (push_sync_packet != SYNC_NONE) {
					prepared->create_cnt[0] += 1;
					acl_stash_sync_record(
						dp_worker,
						prepared,
						&acl_family_state(
							 prepared,
							 family_of[idx]
						)
							 ->stash,
						packet,
						push_sync_packet
					);
				}
			} else {
				prepared->no_match_cnt[0] += 1;

				packet_front_drop(packet_front, packet);
			}
		}
	}
}

static void
acl_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	acl_handle(dp_worker, module_ectx, packet_front, ACL_LOOKUP_RFC);
}

static void
acl_handle_graph(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	acl_handle(dp_worker, module_ectx, packet_front, ACL_LOOKUP_DAG);
}

static void
acl_handle_lanes(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	acl_handle(dp_worker, module_ectx, packet_front, ACL_LOOKUP_LANES);
}

// Bind the packet handler and prepare its counters, state links and lookups.
//
// The device class holds for every packet of the context. It selects a
// graph root, service row or middle joint row for each family.
// An unknown worker links no stash and writes no sync records.
static int
acl_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	uint64_t worker_idx = fwstate_stash_worker_idx(module_ectx);
	struct acl_module_config *acl_config =
		container_of(cp_module, struct acl_module_config, cp_module);

	// An absent or zeroed buffer leaves every value at its absent
	// state: no state table, no rule counter handle array.
	struct acl_prepared *prepared = module_ectx->abs_module_prepared;
	if (prepared == NULL) {
		return 0;
	}

	struct counter_storage *counter_storage =
		module_ectx->abs_counter_storage;

	prepared->allow_cnt = counter_get_address(
		acl_config->action_allow_counter_id, counter_storage
	);
	prepared->deny_cnt = counter_get_address(
		acl_config->action_deny_counter_id, counter_storage
	);
	prepared->create_cnt = counter_get_address(
		acl_config->action_create_state_counter_id, counter_storage
	);
	prepared->check_pass_cnt = counter_get_address(
		acl_config->action_check_pass_counter_id, counter_storage
	);
	prepared->check_miss_cnt = counter_get_address(
		acl_config->action_check_miss_counter_id, counter_storage
	);
	prepared->sync_cnt = counter_get_address(
		acl_config->sync_sent_counter_id, counter_storage
	);
	prepared->sync_overflow_cnt = counter_get_address(
		acl_config->sync_overflow_counter_id, counter_storage
	);
	prepared->invalid_cnt = counter_get_address(
		acl_config->action_invalid_counter_id, counter_storage
	);
	prepared->non_term_cnt = counter_get_address(
		acl_config->action_non_term_counter_id, counter_storage
	);
	prepared->no_match_cnt = counter_get_address(
		acl_config->no_match_counter_id, counter_storage
	);

	// Rule counters are resolved per matched target; hoisting the
	// lookup array leaves a single hop per packet.
	struct counter_storage *rules_storage = module_ectx_counter_storage(
		module_ectx, acl_config->rules_registry_idx
	);
	prepared->rules_handles =
		(rules_storage != NULL)
			? ADDR_OF_NONNULL(&rules_storage->counter_value_handles)
			: NULL;

	// Linked map objects' fwtables and stashes, one per family. NULL when
	// the config declared no link for the family, in which case
	// CHECK_STATE finds no state and no sync record is written for that
	// family.
	struct cp_object *fw4object = NULL;
	struct cp_object *fw6object = NULL;
	if (acl_config->v4_object_link_idx != ACL_OBJECT_LINK_NONE) {
		struct module_object_link_ectx *link = object_link_get_address(
			module_ectx, acl_config->v4_object_link_idx
		);
		if (link != NULL) {
			fw4object = link->abs_object_ectx->abs_cp_object;
		}
	}
	if (acl_config->v6_object_link_idx != ACL_OBJECT_LINK_NONE) {
		struct module_object_link_ectx *link = object_link_get_address(
			module_ectx, acl_config->v6_object_link_idx
		);
		if (link != NULL) {
			fw6object = link->abs_object_ectx->abs_cp_object;
		}
	}
	fwstate_map_v4_object_link(fw4object, worker_idx, &prepared->fw4);
	fwstate_map_v6_object_link(fw6object, worker_idx, &prepared->fw6);

	const struct acl_classifier_core4 *core4 =
		&acl_config->classifier_core4;
	const struct acl_classifier_core6 *core6 =
		&acl_config->classifier_core6;
	prepared->src4 = classify_net4_root_of(&core4->net4_src_attr);
	prepared->dst4 = classify_net4_root_of(&core4->net4_dst_attr);
	prepared->src6 = classify_net6_roots_of(&core6->net6_src_attr);
	prepared->dst6 = classify_net6_roots_of(&core6->net6_dst_attr);

	uint32_t device_id = module_ectx->module_device_id;
	prepared->l2_rule = vline_get(
		(struct vline *)&acl_config->filter_l2.rule_map,
		acl_lookup_device(
			&acl_config->classifier_l2.dev_attr, device_id
		)
	);
	if (acl_config->graph4.lanes.code_words != 0) {
		acl_lanes_prepare(
			&prepared->lanes4,
			&acl_config->graph4,
			acl_lookup_device(&core4->dev_attr, device_id)
		);
		acl_lanes_prepare(
			&prepared->lanes6,
			&acl_config->graph6,
			acl_lookup_device(&core6->dev_attr, device_id)
		);
		module_ectx->handler = acl_handle_lanes;
		return 0;
	}
	if (acl_config->graph4.words.elem_len != 0) {
		acl_graph_prepare(
			&prepared->graph4,
			&acl_config->graph4.words,
			acl_lookup_device(&core4->dev_attr, device_id)
		);
		acl_graph_prepare(
			&prepared->graph6,
			&acl_config->graph6.words,
			acl_lookup_device(&core6->dev_attr, device_id)
		);
		module_ectx->handler = acl_handle_graph;
		return 0;
	}

	module_ectx->handler = acl_handle_packets;
	const struct acl_filter_ip4 *filter4 = &acl_config->filter_ip4;
	const struct acl_filter_ip6 *filter6 = &acl_config->filter_ip6;
	// The TCP vacuous joint of a ruleset without vacuous port rules is
	// zeroed and has no base, which its lookup gate tests.
	prepared->rows4 = (struct acl_family_rows){
		.nets_joint = value_table_rows(&core4->nets_joint),
		.proto_joint = value_table_rows(&core4->proto_joint),
		.plain_proto_joint =
			value_table_rows(&filter4->plain_proto_joint),
		.root_joint = value_table_rows(&filter4->root_joint),
		.ports_joint =
			value_table_rows(&acl_config->classifier_ports4.joint),
		.flags_joint = value_table_rows(
			&acl_config->classifier_tcp4.flags_joint
		),
		.tcp_root_joint =
			rule_table_rows(&acl_config->filter_ip4_tcp.root_joint),
		.tcp_vac_joint =
			rule_table_rows(&acl_config->filter_ip4_tcp.vac_joint),
		.udp_root_joint =
			rule_table_rows(&acl_config->filter_ip4_udp.root_joint),
		.icmp_root_joint =
			rule_table_rows(&acl_config->filter_ip4_icmp.root_joint
			),
	};
	prepared->rows6 = (struct acl_family_rows){
		.nets_joint = value_table_rows(&core6->nets_joint),
		.proto_joint = value_table_rows(&core6->proto_joint),
		.plain_proto_joint =
			value_table_rows(&filter6->plain_proto_joint),
		.root_joint = value_table_rows(&filter6->root_joint),
		.ports_joint =
			value_table_rows(&acl_config->classifier_ports6.joint),
		.flags_joint = value_table_rows(
			&acl_config->classifier_tcp6.flags_joint
		),
		.tcp_root_joint =
			rule_table_rows(&acl_config->filter_ip6_tcp.root_joint),
		.tcp_vac_joint =
			rule_table_rows(&acl_config->filter_ip6_tcp.vac_joint),
		.udp_root_joint =
			rule_table_rows(&acl_config->filter_ip6_udp.root_joint),
		.icmp_root_joint =
			rule_table_rows(&acl_config->filter_ip6_icmp.root_joint
			),
	};
	const struct value_rows mid4 = value_table_rows(&core4->mid_joint);
	const struct value_rows mid6 = value_table_rows(&core6->mid_joint);
	prepared->mid4_row = value_rows_row(
		&mid4, acl_lookup_device(&core4->dev_attr, device_id)
	);
	prepared->mid6_row = value_rows_row(
		&mid6, acl_lookup_device(&core6->dev_attr, device_id)
	);
	const struct value_rows frag4 = value_table_rows(
		&acl_config->classifier_frag4.frag_attr.value_table
	);
	const struct value_rows frag6 = value_table_rows(
		&acl_config->classifier_frag6.frag_attr.value_table
	);
	for (uint32_t fragment = 0; fragment < 2; ++fragment) {
		prepared->frag4_classes[fragment] =
			value_rows_get(&frag4, 0, fragment);
		prepared->frag6_classes[fragment] =
			value_rows_get(&frag6, 0, fragment);
	}

	return 0;
}

// Refuses the generation when a table or a tree of the module does not hold
// its elements.
static int
acl_module_check(const struct acl_module_config *config) {
	const struct value_table *joints[] = {
		&config->classifier_core4.nets_joint,
		&config->classifier_core4.proto_joint,
		&config->classifier_core4.mid_joint,
		&config->classifier_frag4.frag_attr.value_table,
		&config->classifier_ports4.joint,
		&config->classifier_tcp4.flags_joint,
		&config->filter_ip4.plain_proto_joint,
		&config->filter_ip4.root_joint,
		&config->classifier_core6.nets_joint,
		&config->classifier_core6.proto_joint,
		&config->classifier_core6.mid_joint,
		&config->classifier_frag6.frag_attr.value_table,
		&config->classifier_ports6.joint,
		&config->classifier_tcp6.flags_joint,
		&config->filter_ip6.plain_proto_joint,
		&config->filter_ip6.root_joint,
	};
	for (size_t idx = 0; idx < sizeof(joints) / sizeof(joints[0]); ++idx) {
		int rc = value_table_check(joints[idx]);
		if (rc != 0) {
			return rc;
		}
	}
	const struct rule_table *rule_tables[] = {
		&config->filter_ip4_tcp.root_joint,
		&config->filter_ip4_tcp.vac_joint,
		&config->filter_ip4_udp.root_joint,
		&config->filter_ip4_icmp.root_joint,
		&config->filter_ip6_tcp.root_joint,
		&config->filter_ip6_tcp.vac_joint,
		&config->filter_ip6_udp.root_joint,
		&config->filter_ip6_icmp.root_joint,
	};
	for (size_t idx = 0; idx < sizeof(rule_tables) / sizeof(rule_tables[0]);
	     ++idx) {
		int rc = rule_table_check(rule_tables[idx]);
		if (rc != 0) {
			return rc;
		}
	}
	const struct acl_classifier_core4 *core4 = &config->classifier_core4;
	const struct acl_classifier_core6 *core6 = &config->classifier_core6;

	// Both families share one handler. Each family must supply exactly
	// one of a graph and an RFC network joint.
	bool graph4 = config->graph4.words.elem_len != 0;
	bool graph6 = config->graph6.words.elem_len != 0;
	bool lanes4 = config->graph4.lanes.code_words != 0;
	bool lanes6 = config->graph6.lanes.code_words != 0;
	if (graph4 != graph6 || lanes4 != lanes6 || (lanes4 && !graph4)) {
		return -EINVAL;
	}
	bool joint4 = core4->nets_joint.values.elem_len != 0;
	bool joint6 = core6->nets_joint.values.elem_len != 0;
	if (graph4 == joint4 || graph6 == joint6) {
		return -EINVAL;
	}
	if (lanes4) {
		int rc = acl_lanes_check(&config->graph4);
		if (rc != 0) {
			return rc;
		}
		rc = acl_lanes_check(&config->graph6);
		if (rc != 0) {
			return rc;
		}
	} else if (graph4) {
		int rc = acl_graph_check(&config->graph4.words);
		if (rc != 0) {
			return rc;
		}
		rc = acl_graph_check(&config->graph6.words);
		if (rc != 0) {
			return rc;
		}
	}
	int rc = classify_net4_check(&core4->net4_src_attr);
	if (rc != 0) {
		return rc;
	}
	rc = classify_net4_check(&core4->net4_dst_attr);
	if (rc != 0) {
		return rc;
	}
	rc = classify_net6_check(&core6->net6_src_attr);
	if (rc != 0) {
		return rc;
	}
	return classify_net6_check(&core6->net6_dst_attr);
}

static int
acl_module_commit(struct dp_config *dp_config, struct cp_module *cp_module) {
	(void)dp_config;

	struct acl_module_config *acl_config =
		container_of(cp_module, struct acl_module_config, cp_module);

	acl_config->abs_targets = ADDR_OF(&acl_config->targets);
	return acl_module_check(acl_config);
}

struct module *
new_module_acl() {
	struct acl_module *module =
		(struct acl_module *)malloc(sizeof(struct acl_module));

	if (module == NULL) {
		return NULL;
	}

	// The loader copies every field of the returned descriptor, so
	// heap garbage must not survive in the ones this constructor
	// leaves unset.
	memset(module, 0, sizeof(*module));

	snprintf(module->module.name, sizeof(module->module.name), "%s", "acl");
	module->module.handler = acl_handle_packets;
	module->module.commit_handler = acl_module_commit;
	module->module.commit_ectx_handler = acl_module_commit_ectx;
	module->module.prepared_size = sizeof(struct acl_prepared);

	return &module->module;
}
