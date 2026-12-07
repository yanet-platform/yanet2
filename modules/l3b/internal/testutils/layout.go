package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_allocation.h"
#include "modules/l3b/dataplane/l3b_backing.h"

static uint32_t l3b_test_layout(void) {
	struct layout_fixture {
		struct l3b_layout_header header;
		uint64_t extent_words[4];
	} mapping = {0};
	const uint64_t start = sizeof(mapping.header);
	const struct l3b_layout_spec spec = {
		.instance = 42,
		.digest = {1},
		.authority = {start, 8},
		.roster = {start + 8, 8},
		.pools = {start + 16, 8},
	};
	struct l3b_layout_spec bad_spec = spec;
	bad_spec.pools.bytes = UINT64_MAX;
	if (l3b_layout_begin(&mapping, sizeof(mapping), NULL) != NULL ||
	    mapping.header.phase != L3B_LAYOUT_FRESH) {
		return 16;
	}
	if (l3b_layout_begin(&mapping, sizeof(mapping), &bad_spec) != NULL ||
	    mapping.header.phase != L3B_LAYOUT_FRESH) {
		return 1;
	}
	struct l3b_layout_header *header = l3b_layout_begin(&mapping, sizeof(mapping), &spec);
	if (header != &mapping.header ||
	    l3b_layout_begin(&mapping, sizeof(mapping), &spec) != NULL ||
	    l3b_layout_attach(&mapping, sizeof(mapping), &spec) != NULL) {
		return 2;
	}
	if (!l3b_layout_publish_ready(header) || l3b_layout_publish_ready(header) ||
	    l3b_layout_begin(&mapping, sizeof(mapping), &spec) != NULL) {
		return 3;
	}
	const struct l3b_layout_header *attached = l3b_layout_attach(&mapping, sizeof(mapping), &spec);
	struct l3b_layout_spec other = spec;
	other.instance++;
	if (attached != &mapping.header ||
	    l3b_layout_attach(&mapping, sizeof(mapping) - 1, &spec) != NULL ||
	    l3b_layout_attach(&mapping, sizeof(mapping), &other) != NULL) {
		return 4;
	}
	if (l3b_layout_resolve(attached, L3B_LAYOUT_POOLS, start + 16, 8, 8) !=
		&mapping.extent_words[2] ||
	    l3b_layout_resolve(attached, L3B_LAYOUT_POOLS, start + 17, 1, 8) != NULL ||
	    l3b_layout_resolve(attached, L3B_LAYOUT_POOLS, start + 16, 9, 8) != NULL ||
	    l3b_layout_resolve(attached, L3B_LAYOUT_POOLS, UINT64_MAX, 1, 1) != NULL) {
		return 5;
	}
	other = spec;
	other.digest[0]++;
	if (l3b_layout_attach(&mapping, sizeof(mapping), &other) != NULL) {
		return 6;
	}
	struct layout_fixture invalid = mapping;
	invalid.header.abi = 1;
	if (l3b_layout_attach(&invalid, sizeof(invalid), &spec) != NULL) {
		return 7;
	}
	invalid = mapping;
	invalid.header.pools.offset = invalid.header.roster.offset;
	other = spec;
	other.pools = invalid.header.pools;
	if (l3b_layout_attach(&invalid, sizeof(invalid), &other) != NULL) {
		return 8;
	}
	if (l3b_layout_resolve(attached, L3B_LAYOUT_ROSTER, start + 16, 1, 1) != NULL) {
		return 9;
	}
	if (l3b_layout_resolve(attached, L3B_LAYOUT_POOLS, start + 8, 1, 1) != NULL) {
		return 10;
	}
	if (l3b_layout_resolve(attached, L3B_LAYOUT_POOLS, start + 24, 1, 1) != NULL) {
		return 11;
	}
	__atomic_store_n(&mapping.header.phase, L3B_LAYOUT_CLOSED, __ATOMIC_SEQ_CST);
	if (l3b_layout_attach(&mapping, sizeof(mapping), &spec) != NULL ||
	    l3b_layout_begin(&mapping, sizeof(mapping), &spec) != NULL ||
	    l3b_layout_publish_ready(header)) {
		return 12;
	}
	struct layout_fixture different = {0};
	other = spec;
	other.pools.offset += 8;
	struct l3b_layout_header *different_header = l3b_layout_begin(&different, sizeof(different), &other);
	if (different_header == NULL || !l3b_layout_publish_ready(different_header) ||
	    l3b_layout_attach(&different, sizeof(different), &other) != different_header ||
	    l3b_layout_attach(&different, sizeof(different), &spec) != NULL) {
		return 13;
	}
	other.pools.bytes -= 1;
	if (l3b_layout_attach(&different, sizeof(different), &other) != NULL) {
		return 14;
	}
	invalid = different;
	invalid.header.magic = 0;
	other.pools.bytes += 1;
	if (l3b_layout_attach(&invalid, sizeof(invalid), &other) != NULL) {
		return 15;
	}
	// The same ABI number, digest and extents cannot admit the pre-catalogue format.
	invalid.header.magic = UINT64_C(0x59414e45544c3342);
	if (l3b_layout_attach(&invalid, sizeof(invalid), &other) != NULL) {
		return 17;
	}
	return 0;
}

struct l3b_test_payload {
	struct l3b_allocation_header allocation;
	uint64_t value;
};

struct l3b_test_shared_layout {
	struct l3b_layout_header header;
	struct l3b_root root;
	uint64_t allocation_high_water;
	struct l3b_root_guard guard;
	struct l3b_test_payload payload;
	struct l3b_test_payload alternate;
};

static const struct l3b_layout_spec l3b_test_shared_spec = {
	.instance = 42,
	.digest = {1},
	.authority = {offsetof(struct l3b_test_shared_layout, root), 2 * sizeof(uint64_t)},
	.roster = {offsetof(struct l3b_test_shared_layout, guard), sizeof(struct l3b_root_guard)},
	.pools = {offsetof(struct l3b_test_shared_layout, payload), 2 * sizeof(struct l3b_test_payload)},
};

static bool l3b_test_shared_publish(void *base, size_t bytes, uint64_t value) {
	if (bytes < sizeof(struct l3b_test_shared_layout)) {
		return false;
	}
	struct l3b_layout_header *header = l3b_layout_begin(base, bytes, &l3b_test_shared_spec);
	if (header == NULL) {
		return false;
	}
	struct l3b_test_shared_layout *mapping = base;
	mapping->payload.allocation.identity = l3b_allocation_reserve_ids(&mapping->allocation_high_water, 1);
	mapping->payload.value = value;
	return mapping->payload.allocation.identity != 0 &&
	       l3b_root_publish(&mapping->root, 0, header->pools.offset) &&
	       l3b_layout_publish_ready(header);
}

static bool l3b_test_shared_read(const struct l3b_layout_header *header, uint64_t expected) {
	struct l3b_root *root = l3b_layout_resolve(
		header, L3B_LAYOUT_AUTHORITY, header->authority.offset, sizeof(*root), _Alignof(struct l3b_root)
	);
	struct l3b_root_guard *guard = l3b_layout_resolve(
		header, L3B_LAYOUT_ROSTER, header->roster.offset, sizeof(*guard), _Alignof(struct l3b_root_guard)
	);
	if (root == NULL || guard == NULL || l3b_root_acquire_once(root, guard) != L3B_ROOT_ACQUIRED) {
		return false;
	}
	const struct l3b_test_payload *payload = l3b_allocation_resolve_guarded(
		header, guard, (struct l3b_allocation_ref){header->pools.offset, 1},
		(struct l3b_layout_extent){offsetof(struct l3b_test_shared_layout, payload), sizeof(*payload)},
		sizeof(*payload), _Alignof(struct l3b_test_payload)
	);
	bool matches = payload != NULL && payload->value == expected;
	l3b_root_guard_release(guard);
	return matches;
}

static bool l3b_test_publish_fd(int fd, size_t bytes, uint64_t value, bool incomplete) {
	void *base = l3b_backing_map(fd, bytes);
	if (base == MAP_FAILED) {
		return false;
	}
	bool initialized = incomplete
		? l3b_layout_begin(base, bytes, &l3b_test_shared_spec) != NULL
		: l3b_test_shared_publish(base, bytes, value);
	return munmap(base, bytes) == 0 && initialized;
}

static bool l3b_test_attach_fd(int fd, size_t bytes, const uint64_t *value) {
	const struct l3b_layout_header *layout = l3b_backing_attach(fd, bytes, &l3b_test_shared_spec);
	if (layout == NULL) {
		return false;
	}
	bool matches = value == NULL || l3b_test_shared_read(layout, *value);
	return munmap((void *)layout, bytes) == 0 && matches;
}

static bool l3b_test_allocation_ref(void) {
	struct l3b_test_shared_layout mapping = {0};
	if (!l3b_test_shared_publish(&mapping, sizeof(mapping), 42)) {
		return false;
	}
	const struct l3b_layout_header *layout = l3b_layout_attach(
		&mapping, sizeof(mapping), &l3b_test_shared_spec
	);
	if (layout == NULL) {
		return false;
	}
	const uint64_t location = layout->pools.offset;
	const uint64_t alternate = offsetof(struct l3b_test_shared_layout, alternate);
	const size_t bytes = sizeof(mapping.payload);
	const size_t alignment = _Alignof(struct l3b_test_payload);
	const struct l3b_layout_extent block = {offsetof(struct l3b_test_shared_layout, payload), bytes};
	struct l3b_allocation_ref stale = {location, 1};
	if (l3b_allocation_resolve_guarded(layout, &mapping.guard, stale, block, bytes, alignment) != NULL) {
		return false;
	}
	if (l3b_root_acquire_once(&mapping.root, &mapping.guard) != L3B_ROOT_ACQUIRED ||
	    l3b_allocation_resolve_guarded(layout, &mapping.guard, stale, block, bytes, alignment) != &mapping.payload ||
	    l3b_layout_resolve(layout, L3B_LAYOUT_POOLS, location, bytes + 1, alignment) == NULL ||
	    l3b_allocation_resolve_guarded(layout, &mapping.guard, stale, block, bytes + 1, alignment) != NULL ||
	    l3b_allocation_resolve_guarded(layout, &mapping.guard, stale,
	        (struct l3b_layout_extent){alternate, bytes}, bytes, alignment) != NULL) {
		return false;
	}
	mapping.alternate.allocation.identity = l3b_allocation_reserve_ids(&mapping.allocation_high_water, 1);
	if (!l3b_root_publish(&mapping.root, location, alternate) ||
	    l3b_root_guards_clear(&mapping.guard, 1, location)) {
		return false;
	}
	l3b_root_guard_release(&mapping.guard);
	if (!l3b_root_guards_clear(&mapping.guard, 1, location)) {
		return false;
	}

	mapping.payload.allocation.identity = l3b_allocation_reserve_ids(&mapping.allocation_high_water, 1);
	if (!l3b_root_publish(&mapping.root, alternate, location) ||
	    l3b_root_acquire_once(&mapping.root, &mapping.guard) != L3B_ROOT_ACQUIRED) {
		return false;
	}
	bool matches = l3b_allocation_resolve_guarded(layout, &mapping.guard, stale, block, bytes, alignment) == NULL &&
		l3b_allocation_resolve_guarded(layout, &mapping.guard, (struct l3b_allocation_ref){location, 0}, block, bytes, alignment) == NULL &&
		l3b_allocation_resolve_guarded(layout, &mapping.guard, (struct l3b_allocation_ref){0, 3}, block, bytes, alignment) == NULL &&
		l3b_allocation_resolve_guarded(layout, &mapping.guard, (struct l3b_allocation_ref){location, 3}, block, bytes, alignment) == &mapping.payload;
	l3b_root_guard_release(&mapping.guard);
	return matches;
}

static bool l3b_test_allocation_ids(void) {
	uint64_t high_water = 0;
	return l3b_allocation_reserve_ids(&high_water, 0) == 0 &&
	       l3b_allocation_reserve_ids(&high_water, 2) == 1 &&
	       l3b_allocation_reserve_ids(&high_water, UINT64_MAX) == 0 &&
	       l3b_allocation_reserve_ids(&high_water, UINT64_MAX - 2) == 3 &&
	       l3b_allocation_reserve_ids(&high_water, 1) == 0 &&
	       high_water == UINT64_MAX;
}
*/
import "C"

// LayoutValidationFailure returns the failed attach checkpoint, or zero.
func LayoutValidationFailure() uint32 {
	return uint32(C.l3b_test_layout())
}

// CreateBacking allocates sealed shared storage for the layout fixture.
func CreateBacking(bytes int) (int, error) {
	fd, err := C.l3b_backing_create(C.size_t(bytes))
	if fd < 0 {
		return -1, err
	}
	return int(fd), nil
}

// PublishSharedRoot initializes the supplied backing, optionally stopping before READY.
func PublishSharedRoot(fd int, bytes int, value uint64, incomplete bool) bool {
	return bool(C.l3b_test_publish_fd(C.int(fd), C.size_t(bytes), C.uint64_t(value), C.bool(incomplete)))
}

// AttachSharedRoot checks attachment and, if supplied, the guarded payload value.
func AttachSharedRoot(fd int, bytes int, expected *uint64) bool {
	var value *C.uint64_t
	if expected != nil {
		converted := C.uint64_t(*expected)
		value = &converted
	}
	return bool(C.l3b_test_attach_fd(C.int(fd), C.size_t(bytes), value))
}

// AllocationReferenceMatchesIdentity checks block bounds and rejects old references after reuse.
func AllocationReferenceMatchesIdentity() bool {
	return bool(C.l3b_test_allocation_ref())
}

// AllocationIdentityRangesDoNotWrap checks issuance, overflow and exhaustion.
func AllocationIdentityRangesDoNotWrap() bool {
	return bool(C.l3b_test_allocation_ids())
}
