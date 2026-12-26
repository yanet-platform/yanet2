#pragma once

/*
 * Module authored attribute lookups of the acl classifiers.
 *
 * Each leaf routine reads one attribute classifier the compile side
 * produced and yields the class of every packet of a batch. The network
 * lookups classify straight out of the packets: the library lookups ask
 * the getters below for the bytes of an address, and a getter points at
 * where the address lies in the packet. The dispatchers pair the leaves
 * with the joints of the classifier structs as the control plane
 * compiled them.
 *
 * A dispatcher takes at most one handler batch: the scratch of the
 * lookups holds the classes of one batch.
 */

#include <netinet/in.h>
#include <rte_icmp.h>
#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_tcp.h>
#include <rte_udp.h>
#include <stddef.h>
#include <stdint.h>

#include "common/network.h"
#include "common/value.h"

#include "lib/classify/classifiers/device.h"
#include "lib/classify/classifiers/line.h"
#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/classifiers/port.h"

#include "lib/classify/query.h"

#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

#include "config.h"

// One fixed batch of the input front processed by the handler; the
// lookups of the dataplane keep their scratch for one batch.
#define ACL_HANDLE_MAX_BATCH 64

// The address families a packet of a batch takes part in.
enum acl_family {
	ACL_FAMILY_NONE = 0,
	ACL_FAMILY_IPV4,
	ACL_FAMILY_IPV6,
};

/*
 * The protocol path a packet takes beside the plain filter of its
 * family.
 *
 * The path selection guarantees a packet of a path the transport header
 * the path attribute reads, so a later fragment, whose transport header
 * the parser does not declare, takes none.
 */
enum acl_path {
	ACL_PATH_NONE = 0,
	ACL_PATH_TCP,
	ACL_PATH_UDP,
	ACL_PATH_ICMP,
};

/*
 * The packets of one address family out of a handler batch, in the order
 * of the batch, with the scratch of their lookups: the core class of
 * each packet and the two sides of the join in progress.
 */
struct acl_family_batch {
	const struct packet *packets[ACL_HANDLE_MAX_BATCH];
	uint32_t core[ACL_HANDLE_MAX_BATCH];
	uint32_t left[ACL_HANDLE_MAX_BATCH];
	uint32_t right[ACL_HANDLE_MAX_BATCH];
	// The position of each packet in the handler batch, and its
	// protocol path.
	uint8_t at[ACL_HANDLE_MAX_BATCH];
	uint8_t path[ACL_HANDLE_MAX_BATCH];
	uint32_t count;
};

/*
 * The packets of one protocol path out of a family batch, in the order
 * of the batch, with the core class of each packet and the classes of
 * the attributes of the path.
 */
struct acl_path_batch {
	const struct packet *packets[ACL_HANDLE_MAX_BATCH];
	uint32_t core[ACL_HANDLE_MAX_BATCH];
	uint32_t left[ACL_HANDLE_MAX_BATCH];
	uint32_t right[ACL_HANDLE_MAX_BATCH];
	uint32_t rule[ACL_HANDLE_MAX_BATCH];
	// The position of each packet in the handler batch.
	uint8_t at[ACL_HANDLE_MAX_BATCH];
	uint32_t count;
};

// Resolve the device class of an execution context: the context carries
// the module device id of the device entry it executes under, so the
// device attribute reads that id instead of each packet's device. A
// device outside the module keeps the module device zero.
static inline uint32_t
acl_lookup_device(
	const struct classify_attr_device *attr, uint32_t module_device_id
) {
	uint32_t device_id = module_device_id;
	if (device_id >= attr->line.size) {
		device_id = 0;
	}
	return vline_get((struct vline *)&attr->line, device_id);
}

/*
 * The protocol path of a packet of one address family: by its transport
 * header, none for a later fragment and for a protocol no path reads.
 *
 * The path selection guarantees a packet of a path the transport header
 * the path attribute reads, so a later fragment, whose transport header
 * the parser does not declare, takes none.
 *
 * The ICMP path reads the message type of the ICMP of the family alone,
 * passed as its protocol: the type constraints are kept apart per
 * protocol, so a packet carrying the other one takes no path and its
 * family filter alone classifies it.
 */
static inline uint8_t
acl_packet_path(const struct packet *packet, uint8_t icmp_proto) {
	if (packet->fragment_offset != 0) {
		return ACL_PATH_NONE;
	}
	if (packet->transport_header.type == IPPROTO_TCP) {
		return ACL_PATH_TCP;
	}
	if (packet->transport_header.type == IPPROTO_UDP) {
		return ACL_PATH_UDP;
	}
	if (packet->transport_header.type == icmp_proto) {
		return ACL_PATH_ICMP;
	}
	return ACL_PATH_NONE;
}

/*
 * Points at the bytes of a packet's network header from a byte offset
 * on, as many as asked for, or at zero bytes when they do not lie in the
 * head segment of a chained packet.
 *
 * The bound covers the bytes whole, so a read of them steps no further
 * than the data the segment holds. An absent address classifies as
 * zero.
 */
static inline const uint8_t *
acl_packet_header_bytes(
	const struct packet *packet, uint16_t offset, uint16_t len
) {
	static const uint8_t absent[NET6_LEN];

	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	const uint32_t at = (uint32_t)packet->network_header.offset + offset;
	if (rte_pktmbuf_data_len(mbuf) < at + len) {
		return absent;
	}
	const uint8_t *header = rte_pktmbuf_mtod_offset(
		mbuf, const uint8_t *, packet->network_header.offset
	);
	return header + offset;
}

// The address getters of a batch held as packets: the key getters the
// network lookups of the batch take.
static inline const uint8_t *
acl_packet_net4_src(const void *keys, uint32_t idx) {
	const struct packet *packet = ((const struct packet *const *)keys)[idx];
	return acl_packet_header_bytes(
		packet, offsetof(struct rte_ipv4_hdr, src_addr), NET4_LEN
	);
}

static inline const uint8_t *
acl_packet_net4_dst(const void *keys, uint32_t idx) {
	const struct packet *packet = ((const struct packet *const *)keys)[idx];
	return acl_packet_header_bytes(
		packet, offsetof(struct rte_ipv4_hdr, dst_addr), NET4_LEN
	);
}

static inline const uint8_t *
acl_packet_net6_src(const void *keys, uint32_t idx) {
	const struct packet *packet = ((const struct packet *const *)keys)[idx];
	return acl_packet_header_bytes(
		packet, offsetof(struct rte_ipv6_hdr, src_addr), NET6_LEN
	);
}

static inline const uint8_t *
acl_packet_net6_dst(const void *keys, uint32_t idx) {
	const struct packet *packet = ((const struct packet *const *)keys)[idx];
	return acl_packet_header_bytes(
		packet, offsetof(struct rte_ipv6_hdr, dst_addr), NET6_LEN
	);
}

// The IP protocol number of the packet, read out of the IP header by
// the parser: present for every IP packet, later fragments included.
//
// A non-initial fragment carries the protocol with the
// header-unavailable tag set in the upper bits - the low byte keeps
// the declared protocol, so protocol-only rules keep matching the
// fragment - and the tag is masked away here. The protocol paths
// never see a tagged type: their batches take offset zero packets
// only, the transport header of which the parser guarantees present.
static inline void
acl_lookup_ipproto(
	const struct classify_attr_line *attr,
	const struct packet **packets,
	uint32_t *results,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		results[idx] = vline_get(
			(struct vline *)&attr->line,
			packets[idx]->transport_header.type & 0xff
		);
	}
}

/*
 * The plain path protocol value of the packet: the IP protocol number
 * of the authored 16 bit encoding, carried in the high byte with the
 * zero subtype below it - the packets without a transport specific
 * byte resolve at the zero subtype.
 *
 * The protocol is read out of the transport header type the parser
 * declares: later fragments carry it with the header-unavailable tag
 * set in the upper bits, and the low byte keeps the declared
 * protocol, so the tag is masked away exactly as in the core lookup.
 */
static inline void
acl_lookup_plain_ipproto(
	const struct classify_attr_line *attr,
	const struct packet **packets,
	uint32_t *results,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		results[idx] = vline_get(
			(struct vline *)&attr->line,
			(packets[idx]->transport_header.type & 0xff) << 8
		);
	}
}

/*
 * The TCP flags byte of the packet. The path selection guarantees the
 * packets of the batch carry a TCP transport header at offset zero -
 * the flags byte sits after the ports and the sequence and
 * acknowledgment numbers.
 *
 * The parser validates the transport header against the whole packet
 * length, so a chained packet can carry the byte past the head
 * segment; the read below stays bounded by the bytes actually
 * classified.
 */
static inline void
acl_lookup_tcp_flags(
	const struct classify_attr_line *attr,
	const struct packet **packets,
	uint32_t *results,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		const struct packet *packet = packets[idx];
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		uint32_t flags = 0;

		if (rte_pktmbuf_data_len(mbuf) >=
		    packet->transport_header.offset + 14) {
			struct rte_tcp_hdr *tcp_hdr = rte_pktmbuf_mtod_offset(
				mbuf,
				struct rte_tcp_hdr *,
				packet->transport_header.offset
			);
			flags = tcp_hdr->tcp_flags;
		}

		results[idx] = vline_get((struct vline *)&attr->line, flags);
	}
}

/*
 * The leading type byte of an ICMP message of the family of the batch.
 * The path selection guarantees the packets of the batch carry a message
 * of that protocol at offset zero; a bare echo header carries the type
 * byte without the rest of the full struct.
 */
static inline void
acl_lookup_icmp_type(
	const struct classify_attr_line *attr,
	const struct packet **packets,
	uint32_t *results,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		const struct packet *packet = packets[idx];
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		uint32_t type = 0;

		if (rte_pktmbuf_data_len(mbuf) >
		    packet->transport_header.offset) {
			type = *((uint8_t *)rte_pktmbuf_mtod_offset(
				mbuf, uint8_t *, packet->transport_header.offset
			));
		}

		results[idx] = vline_get((struct vline *)&attr->line, type);
	}
}

/*
 * Classifies both port attributes of a packet in one read.
 *
 * The port pair occupies the first four bytes of the TCP and the UDP
 * segment, so one word read and one byteswap cover both attributes,
 * and each resolves through its line as it is read. The path selection
 * guarantees the packets of the batch carry a transport header of one
 * of the two protocols at offset zero; the rest of the header can sit
 * in a later segment of a chained packet, and a pair that does not lie
 * in the head segment resolves as zero.
 */
static inline void
acl_lookup_ports(
	const struct classify_attr_port *src_attr,
	const struct classify_attr_port *dst_attr,
	const struct packet **packets,
	uint32_t *src_results,
	uint32_t *dst_results,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		const struct packet *packet = packets[idx];
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		uint32_t ports = 0;

		if (rte_pktmbuf_data_len(mbuf) >=
		    packet->transport_header.offset + 4) {
			uint32_t raw;
			memcpy(&raw,
			       rte_pktmbuf_mtod_offset(
				       mbuf,
				       const void *,
				       packet->transport_header.offset
			       ),
			       sizeof(raw));
			ports = rte_be_to_cpu_32(raw);
		}

		src_results[idx] =
			vline_get((struct vline *)&src_attr->line, ports >> 16);
		dst_results[idx] = vline_get(
			(struct vline *)&dst_attr->line, ports & 0xffff
		);
	}
}

/*
 * Inline dispatchers of the dataplane hot path. Every leaf routine and
 * every library core is called by name, so the compiler inlines the
 * leaves with their packet getters into the dispatcher body and no per
 * attribute indirect dispatch remains.
 *
 * The family results share the core classification: the core
 * dispatcher evaluates the four family attributes once per family
 * batch, and the plain filter and the protocol paths combine their own
 * classes with the core classes through their root joints.
 */
static inline void
acl_classify_core4(
	const struct acl_classifier_core4 *cls,
	const struct acl_prepared *prepared,
	struct acl_family_batch *batch
) {
	uint32_t count = batch->count;
	const uint32_t *mid_row = prepared->mid4_row;
	const struct value_rows proto_joint = prepared->rows4.proto_joint;

	classify_net4_lookup_by(
		&prepared->src4,
		acl_packet_net4_src,
		batch->packets,
		batch->left,
		count
	);
	classify_net4_lookup_by(
		&prepared->dst4,
		acl_packet_net4_dst,
		batch->packets,
		batch->right,
		count
	);
	// The joint stages chain in place through the class arrays, so
	// they need no frame of their own.
	//
	// Every join consumes the partial classes of its two sides and
	// leaves its own in the array of its left side. The device side is
	// the context constant, so the middle join resolves through its one
	// row and the last join writes the core classes straight into the
	// batch. The destination classes are of no further use once the pair
	// is joined: the protocol classes take their place.
	classify_joint_lookup(
		&prepared->rows4.nets_joint,
		batch->left,
		batch->right,
		batch->left,
		count
	);
	acl_lookup_ipproto(
		&cls->ipproto_attr, batch->packets, batch->right, count
	);
	for (uint32_t idx = 0; idx < count; ++idx) {
		batch->core[idx] = value_rows_get(
			&proto_joint,
			mid_row[batch->left[idx]],
			batch->right[idx]
		);
	}
}

static inline void
acl_classify_core6(
	const struct acl_classifier_core6 *cls,
	const struct acl_prepared *prepared,
	struct acl_family_batch *batch
) {
	uint32_t count = batch->count;
	const uint32_t *mid_row = prepared->mid6_row;
	const struct value_rows proto_joint = prepared->rows6.proto_joint;

	classify_net6_lookup_by(
		&prepared->src6,
		acl_packet_net6_src,
		batch->packets,
		batch->left,
		count
	);
	classify_net6_lookup_by(
		&prepared->dst6,
		acl_packet_net6_dst,
		batch->packets,
		batch->right,
		count
	);
	// The joint stages chain in place as the ones of the ip4 core do,
	// the protocol classes taking the place of the destination classes
	// once the pair is joined.
	classify_joint_lookup(
		&prepared->rows6.nets_joint,
		batch->left,
		batch->right,
		batch->left,
		count
	);
	acl_lookup_ipproto(
		&cls->ipproto_attr, batch->packets, batch->right, count
	);
	for (uint32_t idx = 0; idx < count; ++idx) {
		batch->core[idx] = value_rows_get(
			&proto_joint,
			mid_row[batch->left[idx]],
			batch->right[idx]
		);
	}
}

/*
 * The rules of the plain filter of a family batch: the plain protocol
 * line joins onto the core classes, the fragment class closes the root,
 * and the root joint yields the rule directly.
 *
 * Each rule lands in the slot of its packet among the rules of the
 * handler batch, which no filter wrote before.
 */
static inline void
acl_classify_plain(
	const struct acl_classifier_plain *cls,
	const struct acl_family_rows *rows,
	const uint32_t *frag_classes,
	struct acl_family_batch *batch,
	uint32_t *rules
) {
	uint32_t count = batch->count;

	acl_lookup_plain_ipproto(
		&cls->ipproto_attr, batch->packets, batch->left, count
	);
	classify_joint_lookup(
		&rows->plain_proto_joint,
		batch->core,
		batch->left,
		batch->left,
		count
	);
	const struct value_rows root_joint = rows->root_joint;
	for (uint32_t idx = 0; idx < count; ++idx) {
		const struct packet *packet = batch->packets[idx];
		uint32_t fragment = packet->fragment_offset > 0 ? 1 : 0;
		rules[batch->at[idx]] = value_rows_get(
			&root_joint, batch->left[idx], frag_classes[fragment]
		);
	}
}

// Fills the path batch with the packets of one protocol path out of a
// family batch, in the order of the batch.
static inline void
acl_path_batch_fill(
	const struct acl_family_batch *family,
	uint8_t path,
	struct acl_path_batch *paths
) {
	uint32_t count = 0;
	for (uint32_t idx = 0; idx < family->count; ++idx) {
		if (family->path[idx] != path) {
			continue;
		}
		paths->packets[count] = family->packets[idx];
		paths->core[count] = family->core[idx];
		paths->at[count] = family->at[idx];
		++count;
	}
	paths->count = count;
}

/*
 * Merges the rules of a path batch into the rules of the handler batch,
 * keeping the first match by rule order: each filter resolves its own
 * projection to the first rule covering the packet, so the first match
 * is the smaller of the two rule indices, and the invalid rule of a
 * packet no rule of the path covers leaves the rule it has.
 */
static inline void
acl_path_batch_merge(const struct acl_path_batch *paths, uint32_t *rules) {
	for (uint32_t idx = 0; idx < paths->count; ++idx) {
		uint32_t *rule = rules + paths->at[idx];
		if (paths->rule[idx] < *rule) {
			*rule = paths->rule[idx];
		}
	}
}

/*
 * The protocol path dispatchers of the dataplane hot path.
 *
 * Every leaf routine is called by name over the packets of the path.
 *
 * The tcp path evaluates the ports pair and the flags leaf, joins the
 * flags classes onto the ports classes through the flags joint and
 * resolves the root joint over the result and the core classes. The udp
 * path resolves the root joint over the ports classes and the core
 * classes. The icmp path resolves the root joint over the type classes
 * and the core classes.
 *
 * The rules with both port sides vacuous resolve through the
 * without-ports decodings instead, merged by rule order at lookup time.
 * The tcp side keeps the flags constraint through its own joint over
 * the core classes; the udp side resolves on the core classes alone. A
 * ruleset without such rules leaves the table or the line empty and
 * skips the lookups.
 */
static inline void
acl_classify_tcp(
	const struct acl_classifier_ports *ports,
	const struct acl_classifier_tcp *tcp,
	const struct acl_family_rows *rows,
	const struct acl_family_batch *family,
	struct acl_path_batch *paths,
	uint32_t *rules
) {
	acl_path_batch_fill(family, ACL_PATH_TCP, paths);
	uint32_t count = paths->count;
	if (count == 0) {
		return;
	}

	acl_lookup_ports(
		&ports->src_attr,
		&ports->dst_attr,
		paths->packets,
		paths->left,
		paths->right,
		count
	);
	classify_joint_lookup(
		&rows->ports_joint,
		paths->left,
		paths->right,
		paths->left,
		count
	);
	acl_lookup_tcp_flags(
		&tcp->flags_attr, paths->packets, paths->right, count
	);
	// The flags classes join onto the ports classes, which carry the
	// result onward.
	classify_joint_lookup(
		&rows->flags_joint,
		paths->left,
		paths->right,
		paths->left,
		count
	);
	classify_rule_table_lookup(
		&rows->tcp_root_joint,
		paths->core,
		paths->left,
		paths->rule,
		count
	);
	if (rows->tcp_vac_joint.rows.base != NULL) {
		// The core classes joined with the flags classes alone;
		// the flags classes are of no further use and carry the
		// result.
		classify_rule_table_lookup(
			&rows->tcp_vac_joint,
			paths->core,
			paths->right,
			paths->right,
			count
		);
		classify_results_min(paths->rule, paths->right, count);
	}
	acl_path_batch_merge(paths, rules);
}

static inline void
acl_classify_udp(
	const struct acl_classifier_ports *ports,
	const struct acl_family_rows *rows,
	const struct vline *vac_rule_map,
	const struct acl_family_batch *family,
	struct acl_path_batch *paths,
	uint32_t *rules
) {
	acl_path_batch_fill(family, ACL_PATH_UDP, paths);
	uint32_t count = paths->count;
	if (count == 0) {
		return;
	}

	acl_lookup_ports(
		&ports->src_attr,
		&ports->dst_attr,
		paths->packets,
		paths->left,
		paths->right,
		count
	);
	classify_joint_lookup(
		&rows->ports_joint,
		paths->left,
		paths->right,
		paths->left,
		count
	);
	classify_rule_table_lookup(
		&rows->udp_root_joint,
		paths->core,
		paths->left,
		paths->rule,
		count
	);
	if (vac_rule_map->size != 0) {
		classify_resolve(
			vac_rule_map, paths->core, paths->right, count
		);
		classify_results_min(paths->rule, paths->right, count);
	}
	acl_path_batch_merge(paths, rules);
}

static inline void
acl_classify_icmp(
	const struct acl_classifier_icmp *icmp,
	const struct acl_family_rows *rows,
	const struct acl_family_batch *family,
	struct acl_path_batch *paths,
	uint32_t *rules
) {
	acl_path_batch_fill(family, ACL_PATH_ICMP, paths);
	uint32_t count = paths->count;
	if (count == 0) {
		return;
	}

	acl_lookup_icmp_type(
		&icmp->type_attr, paths->packets, paths->left, count
	);
	classify_rule_table_lookup(
		&rows->icmp_root_joint,
		paths->core,
		paths->left,
		paths->rule,
		count
	);
	acl_path_batch_merge(paths, rules);
}

// Refuses the generation when a table or a tree of the module does not hold
// its elements.
static inline int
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
	int rc = classify_net4_check(&config->classifier_core4.net4_src_attr);
	if (rc != 0) {
		return rc;
	}
	rc = classify_net4_check(&config->classifier_core4.net4_dst_attr);
	if (rc != 0) {
		return rc;
	}
	rc = classify_net6_check(&config->classifier_core6.net6_src_attr);
	if (rc != 0) {
		return rc;
	}
	return classify_net6_check(&config->classifier_core6.net6_dst_attr);
}

static inline void
acl_prepare_lookup(
	struct acl_module_config *acl_config,
	uint32_t device_id,
	struct acl_prepared *prepared
) {
	const struct acl_classifier_core4 *core4 =
		&acl_config->classifier_core4;
	const struct acl_classifier_core6 *core6 =
		&acl_config->classifier_core6;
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
	prepared->src4 = classify_net4_root_of(&core4->net4_src_attr);
	prepared->dst4 = classify_net4_root_of(&core4->net4_dst_attr);
	prepared->src6 = classify_net6_roots_of(&core6->net6_src_attr);
	prepared->dst6 = classify_net6_roots_of(&core6->net6_dst_attr);

	// The device attribute is one class for the whole context, so the
	// filters read everything that follows from it alone once here:
	// the rule of the rules without networks, the row of the middle
	// joint of each family core, and the fragment classes of each
	// family, which no attribute of the context varies.
	prepared->l2_rule = vline_get(
		(struct vline *)&acl_config->filter_l2.rule_map,
		acl_lookup_device(
			&acl_config->classifier_l2.dev_attr, device_id
		)
	);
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
}

static inline void
acl_lookup_family4(
	struct acl_module_config *acl_config,
	struct acl_prepared *prepared,
	struct acl_family_batch *family,
	struct acl_path_batch *paths,
	uint32_t *rules
) {
	acl_classify_core4(&acl_config->classifier_core4, prepared, family);
	acl_classify_plain(
		&acl_config->classifier_plain4,
		&prepared->rows4,
		prepared->frag4_classes,
		family,
		rules
	);
	acl_classify_tcp(
		&acl_config->classifier_ports4,
		&acl_config->classifier_tcp4,
		&prepared->rows4,
		family,
		paths,
		rules
	);
	acl_classify_udp(
		&acl_config->classifier_ports4,
		&prepared->rows4,
		&acl_config->filter_ip4_udp.vac_rule_map,
		family,
		paths,
		rules
	);
	acl_classify_icmp(
		&acl_config->classifier_icmp4,
		&prepared->rows4,
		family,
		paths,
		rules
	);
}

static inline void
acl_lookup_family6(
	struct acl_module_config *acl_config,
	struct acl_prepared *prepared,
	struct acl_family_batch *family,
	struct acl_path_batch *paths,
	uint32_t *rules
) {
	acl_classify_core6(&acl_config->classifier_core6, prepared, family);
	acl_classify_plain(
		&acl_config->classifier_plain6,
		&prepared->rows6,
		prepared->frag6_classes,
		family,
		rules
	);
	acl_classify_tcp(
		&acl_config->classifier_ports6,
		&acl_config->classifier_tcp6,
		&prepared->rows6,
		family,
		paths,
		rules
	);
	acl_classify_udp(
		&acl_config->classifier_ports6,
		&prepared->rows6,
		&acl_config->filter_ip6_udp.vac_rule_map,
		family,
		paths,
		rules
	);
	acl_classify_icmp(
		&acl_config->classifier_icmp6,
		&prepared->rows6,
		family,
		paths,
		rules
	);
}
