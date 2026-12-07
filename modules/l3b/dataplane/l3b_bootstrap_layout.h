#pragma once

#include "l3b_allocation.h"
#include "l3b_catalogue.h"
#include "l3b_instance.h"
#include "l3b_pool.h"

struct l3b_bootstrap_layout {
	const uint64_t *words;
	size_t count;
};

#ifdef L3B_EXPORT_LAYOUT_WORDS
#define L3B_LAYOUT_WORD_SECTION __attribute__((used, section(".l3b_layout")))
#else
#define L3B_LAYOUT_WORD_SECTION
#endif

/* Bind the bootstrap digest to the C compiler's shared record layout. */
static const uint64_t l3b_layout_words[] L3B_LAYOUT_WORD_SECTION = {
	L3B_LAYOUT_MAGIC,
	L3B_LAYOUT_ABI,
	__BYTE_ORDER__,
	L3B_LAYOUT_FRESH,
	L3B_LAYOUT_INITIALIZING,
	L3B_LAYOUT_READY,
	L3B_LAYOUT_CLOSED,
	L3B_GATE_CLOSED_BIT,
	sizeof(struct l3b_layout_header),
	_Alignof(struct l3b_layout_header),
	offsetof(struct l3b_layout_header, magic),
	offsetof(struct l3b_layout_header, abi),
	offsetof(struct l3b_layout_header, phase),
	offsetof(struct l3b_layout_header, instance),
	offsetof(struct l3b_layout_header, mapping_bytes),
	offsetof(struct l3b_layout_header, digest),
	L3B_LAYOUT_DIGEST_BYTES,
	offsetof(struct l3b_layout_header, authority),
	offsetof(struct l3b_layout_header, roster),
	offsetof(struct l3b_layout_header, pools),
	sizeof(struct l3b_layout_extent),
	_Alignof(struct l3b_layout_extent),
	offsetof(struct l3b_layout_extent, offset),
	offsetof(struct l3b_layout_extent, bytes),
	sizeof(struct l3b_instance_authority),
	_Alignof(struct l3b_instance_authority),
	offsetof(struct l3b_instance_authority, gate),
	offsetof(struct l3b_instance_authority, slot_count),
	offsetof(struct l3b_instance_authority, catalogue),
	offsetof(struct l3b_instance_authority, identity_high_water),
	offsetof(struct l3b_instance_authority, mutation),
	sizeof(struct l3b_catalogue_mutation),
	_Alignof(struct l3b_catalogue_mutation),
	offsetof(struct l3b_catalogue_mutation, owner),
	offsetof(struct l3b_catalogue_mutation, epoch),
	offsetof(struct l3b_catalogue_mutation, intent),
	offsetof(struct l3b_catalogue_mutation, phase),
	L3B_CATALOGUE_PREPARING,
	L3B_CATALOGUE_SEALING,
	L3B_CATALOGUE_READY,
	L3B_CATALOGUE_RETIRING,
	L3B_CATALOGUE_RETIRED,
	L3B_CATALOGUE_ABORTING,
	L3B_CATALOGUE_ABORTED,
	L3B_CATALOGUE_ABORTED_UNSEALED,
	offsetof(struct l3b_catalogue_mutation, retired_token),
	sizeof(struct l3b_root_intent),
	_Alignof(struct l3b_root_intent),
	offsetof(struct l3b_root_intent, predecessor),
	offsetof(struct l3b_root_intent, candidate),
	offsetof(struct l3b_root_intent, operation),
	sizeof(struct l3b_domain_gate),
	_Alignof(struct l3b_domain_gate),
	offsetof(struct l3b_domain_gate, state),
	sizeof(struct l3b_enrollment_slot),
	_Alignof(struct l3b_enrollment_slot),
	offsetof(struct l3b_enrollment_slot, held_epoch),
	offsetof(struct l3b_enrollment_slot, incarnation),
	sizeof(struct l3b_root),
	_Alignof(struct l3b_root),
	offsetof(struct l3b_root, location),
	sizeof(struct l3b_root_guard),
	_Alignof(struct l3b_root_guard),
	offsetof(struct l3b_root_guard, location),
	sizeof(struct l3b_allocation_header),
	_Alignof(struct l3b_allocation_header),
	offsetof(struct l3b_allocation_header, identity),
	sizeof(struct l3b_pool_block),
	_Alignof(struct l3b_pool_block),
	offsetof(struct l3b_pool_block, storage),
	offsetof(struct l3b_pool_block, claim),
	sizeof(struct l3b_pool_claim),
	_Alignof(struct l3b_pool_claim),
	offsetof(struct l3b_pool_claim, allocation),
	offsetof(struct l3b_pool_claim, participant),
	offsetof(struct l3b_pool_claim, operation),
	sizeof(struct l3b_descriptor_header),
	_Alignof(struct l3b_descriptor_header),
	offsetof(struct l3b_descriptor_header, allocation),
	offsetof(struct l3b_descriptor_header, predecessor),
	offsetof(struct l3b_descriptor_header, operation),
	L3B_CATALOGUE_TAG,
	L3B_CATALOGUE_SERVICE,
	L3B_CATALOGUE_VIRTUAL_SERVICE,
	sizeof(struct l3b_catalogue),
	_Alignof(struct l3b_catalogue),
	offsetof(struct l3b_catalogue, descriptor),
	offsetof(struct l3b_catalogue, tag),
	offsetof(struct l3b_catalogue, count),
	offsetof(struct l3b_catalogue, entries),
	sizeof(struct l3b_catalogue_entry),
	_Alignof(struct l3b_catalogue_entry),
	offsetof(struct l3b_catalogue_entry, handle),
	offsetof(struct l3b_catalogue_entry, member_revision),
	offsetof(struct l3b_catalogue_entry, kind),
	offsetof(struct l3b_catalogue_entry, reserved),
	L3B_HANDLE_TAG,
	sizeof(struct l3b_handle),
	_Alignof(struct l3b_handle),
	offsetof(struct l3b_handle, allocation),
	offsetof(struct l3b_handle, parent),
	offsetof(struct l3b_handle, descriptor),
	offsetof(struct l3b_handle, gate),
	offsetof(struct l3b_handle, name),
	offsetof(struct l3b_handle, tag),
	offsetof(struct l3b_handle, kind),
	L3B_HANDLE_DESCRIPTOR_TAG,
	sizeof(struct l3b_handle_descriptor),
	_Alignof(struct l3b_handle_descriptor),
	offsetof(struct l3b_handle_descriptor, header),
	offsetof(struct l3b_handle_descriptor, handle),
	offsetof(struct l3b_handle_descriptor, kind),
	offsetof(struct l3b_handle_descriptor, tag),
};
#undef L3B_LAYOUT_WORD_SECTION

static inline struct l3b_bootstrap_layout
l3b_bootstrap_layout(void) {
	return (struct l3b_bootstrap_layout){
		.words = l3b_layout_words,
		.count = sizeof(l3b_layout_words) / sizeof(l3b_layout_words[0]),
	};
}
