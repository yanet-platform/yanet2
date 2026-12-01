// A structure whose view another package declares, held by value, through
// a pointer and inside an anonymous structure.

#include <stdint.h>

// A member only the external view describes.
struct fixture_member {
	uint64_t word;
};

struct fixture_header {
	struct fixture_member member;
	uint32_t flags;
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

int
main(void) {
	return 0;
}
