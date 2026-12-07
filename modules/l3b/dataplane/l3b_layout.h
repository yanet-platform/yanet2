#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

// Distinguish the catalogue authority prefix from the pre-release layout.
#define L3B_LAYOUT_MAGIC UINT64_C(0x59414e4c33424341)
#define L3B_LAYOUT_ABI 2u
#define L3B_LAYOUT_DIGEST_BYTES 32u

enum l3b_layout_phase {
	L3B_LAYOUT_FRESH,
	L3B_LAYOUT_INITIALIZING,
	L3B_LAYOUT_READY,
	L3B_LAYOUT_CLOSED,
};

struct l3b_layout_extent {
	uint64_t offset;
	uint64_t bytes;
};

enum l3b_layout_region {
	L3B_LAYOUT_AUTHORITY,
	L3B_LAYOUT_ROSTER,
	L3B_LAYOUT_POOLS,
};

/*
 * The fixed control record identifies a fresh shared-memory instance.
 *
 * After the first ready publication, only phase can change. Identity
 * high-water marks live in the authority extent, not in process memory.
 */
struct l3b_layout_header {
	uint64_t magic;
	uint32_t abi;
	uint32_t phase;
	uint64_t instance;
	uint64_t mapping_bytes;
	uint8_t digest[L3B_LAYOUT_DIGEST_BYTES];
	struct l3b_layout_extent authority;
	struct l3b_layout_extent roster;
	struct l3b_layout_extent pools;
};

struct l3b_layout_spec {
	uint64_t instance;
	uint8_t digest[L3B_LAYOUT_DIGEST_BYTES];
	struct l3b_layout_extent authority;
	struct l3b_layout_extent roster;
	struct l3b_layout_extent pools;
};

_Static_assert(
	__atomic_always_lock_free(sizeof(uint32_t), 0),
	"l3b phase must be lock-free"
);
_Static_assert(sizeof(struct l3b_layout_header) == 112, "l3b header size");
_Static_assert(_Alignof(struct l3b_layout_header) >= 8, "l3b header alignment");
_Static_assert(
	offsetof(struct l3b_layout_header, phase) == 12, "l3b phase offset"
);
_Static_assert(
	offsetof(struct l3b_layout_header, digest) == 32, "l3b digest offset"
);
_Static_assert(
	offsetof(struct l3b_layout_header, authority) == 64, "l3b extent offset"
);

static inline bool
l3b_layout_header_fits(const void *base, size_t mapping_bytes) {
	return base != NULL &&
	       mapping_bytes >= sizeof(struct l3b_layout_header) &&
	       (uintptr_t)base % _Alignof(struct l3b_layout_header) == 0;
}

static inline bool
l3b_layout_extents_fit(
	size_t mapping_bytes, const struct l3b_layout_extent extents[static 3]
) {
	uint64_t end = sizeof(struct l3b_layout_header);
	for (size_t idx = 0; idx < 3; ++idx) {
		struct l3b_layout_extent extent = extents[idx];
		if (extent.offset < end || extent.offset > mapping_bytes ||
		    extent.offset % 8 != 0 || extent.bytes == 0 ||
		    extent.bytes > mapping_bytes - extent.offset) {
			return false;
		}
		end = extent.offset + extent.bytes;
	}
	return true;
}

/*
 * Write the control record in a freshly zeroed, exclusively issued mapping.
 *
 * Do not retry on a surviving partially initialized mapping; no participant
 * may adopt its records. The issuing process owns the phase transitions.
 */
static inline struct l3b_layout_header *
l3b_layout_begin(
	void *base, size_t mapping_bytes, const struct l3b_layout_spec *spec
) {
	if (!l3b_layout_header_fits(base, mapping_bytes) || spec == NULL ||
	    spec->instance == 0 ||
	    !l3b_layout_extents_fit(
		    mapping_bytes,
		    (struct l3b_layout_extent[]){
			    spec->authority,
			    spec->roster,
			    spec->pools,
		    }
	    )) {
		return NULL;
	}
	struct l3b_layout_header *header = base;
	uint32_t fresh = L3B_LAYOUT_FRESH;
	if (!__atomic_compare_exchange_n(
		    &header->phase,
		    &fresh,
		    L3B_LAYOUT_INITIALIZING,
		    false,
		    __ATOMIC_SEQ_CST,
		    __ATOMIC_SEQ_CST
	    )) {
		return NULL;
	}
	header->magic = L3B_LAYOUT_MAGIC;
	header->abi = L3B_LAYOUT_ABI;
	header->instance = spec->instance;
	header->mapping_bytes = mapping_bytes;
	memcpy(header->digest, spec->digest, sizeof(header->digest));
	header->authority = spec->authority;
	header->roster = spec->roster;
	header->pools = spec->pools;
	return header;
}

// Only the initializer may publish readiness, after all extents are
// initialized.
static inline bool
l3b_layout_publish_ready(struct l3b_layout_header *header) {
	uint32_t initializing = L3B_LAYOUT_INITIALIZING;
	return __atomic_compare_exchange_n(
		&header->phase,
		&initializing,
		L3B_LAYOUT_READY,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}

/*
 * Resolve an object only within its region in the attached mapping.
 *
 * Use the header returned by attachment while the mapping stays alive.
 * The resolver does not grant enrollment or protect allocation lifetime.
 */
static inline void *
l3b_layout_resolve(
	const struct l3b_layout_header *header,
	enum l3b_layout_region region,
	uint64_t location,
	size_t bytes,
	size_t alignment
) {
	if (header == NULL || location == 0 || bytes == 0 || alignment == 0 ||
	    (alignment & (alignment - 1)) != 0) {
		return NULL;
	}
	struct l3b_layout_extent extent;
	switch (region) {
	case L3B_LAYOUT_AUTHORITY:
		extent = header->authority;
		break;
	case L3B_LAYOUT_ROSTER:
		extent = header->roster;
		break;
	case L3B_LAYOUT_POOLS:
		extent = header->pools;
		break;
	default:
		return NULL;
	}
	if (location < extent.offset) {
		return NULL;
	}
	uint64_t relative = location - extent.offset;
	if (relative > extent.bytes || bytes > extent.bytes - relative) {
		return NULL;
	}
	uintptr_t base = (uintptr_t)header;
	if (location > UINTPTR_MAX - base) {
		return NULL;
	}
	uintptr_t address = base + location;
	return (address & (alignment - 1)) == 0 ? (void *)address : NULL;
}

/*
 * Check the fixed header before exposing any offset-based handle.
 *
 * The caller supplies the expected identity and geometry independently of
 * the mapping. A matching digest alone does not validate stored extents.
 * Attachment still requires enrollment before performing shared effects.
 * Ready is not proof of current ownership or non-resumption.
 */
static inline const struct l3b_layout_header *
l3b_layout_attach(
	const void *base,
	size_t mapping_bytes,
	const struct l3b_layout_spec *expected
) {
	if (!l3b_layout_header_fits(base, mapping_bytes) || expected == NULL ||
	    expected->instance == 0) {
		return NULL;
	}
	const struct l3b_layout_header *header = base;
	if (__atomic_load_n(&header->phase, __ATOMIC_SEQ_CST) !=
		    L3B_LAYOUT_READY ||
	    header->magic != L3B_LAYOUT_MAGIC ||
	    header->abi != L3B_LAYOUT_ABI ||
	    header->instance != expected->instance ||
	    header->mapping_bytes != mapping_bytes ||
	    memcmp(header->digest, expected->digest, L3B_LAYOUT_DIGEST_BYTES) !=
		    0 ||
	    header->authority.offset != expected->authority.offset ||
	    header->authority.bytes != expected->authority.bytes ||
	    header->roster.offset != expected->roster.offset ||
	    header->roster.bytes != expected->roster.bytes ||
	    header->pools.offset != expected->pools.offset ||
	    header->pools.bytes != expected->pools.bytes) {
		return NULL;
	}
	return l3b_layout_extents_fit(
		       mapping_bytes,
		       (struct l3b_layout_extent[]){
			       header->authority,
			       header->roster,
			       header->pools,
		       }
	       )
		       ? header
		       : NULL;
}
