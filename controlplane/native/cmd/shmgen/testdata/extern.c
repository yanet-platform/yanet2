// A structure whose view another package declares, held by value, through
// a pointer and inside an anonymous structure.

#include <stdint.h>

// A member only the external view describes.
struct fixture_member {
	uint64_t word;
};

// FIXTURE_SWAPPED swaps two fields of one size: the size and alignment
// stay, the offsets of both change.
struct fixture_header {
	struct fixture_member member;
#ifdef FIXTURE_SWAPPED
	uint32_t mask;
	uint32_t flags;
#else
	uint32_t flags;
	uint32_t mask;
#endif
};

struct fixture_item {
	uint32_t value;
};

struct fixture_holder {
	struct fixture_header header;
	struct fixture_header *next;
	struct {
		uint8_t count;
		struct fixture_header nested;
	} group;
	struct fixture_item *items;
};

// A structure that holds the external one only as packed bytes.
struct __attribute__((packed)) fixture_packed_holder {
	uint8_t tag;
	struct fixture_header header;
};

// A structure only a pointer of an external one reaches.
struct fixture_target {
	uint64_t word;
};

// An external structure that holds a pointer.
struct fixture_linked {
	uint32_t value;
	struct fixture_target *target;
};

struct fixture_link_holder {
	struct fixture_linked linked;
};

int
main(void) {
	return 0;
}
