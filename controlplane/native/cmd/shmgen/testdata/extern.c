// A structure whose view another package declares, held by value, through
// a pointer and inside an anonymous structure.

#include <stdint.h>

// A member only the external view describes.
struct fixture_member {
	uint64_t word;
};

// One variant build swaps two fields of one size: the size and alignment
// stay, the offsets of both change. Another makes one signed: the layout
// stays, its type changes.
struct fixture_header {
	struct fixture_member member;
#ifdef FIXTURE_SWAPPED
	uint32_t mask;
	uint32_t flags;
#elif defined(FIXTURE_SIGNED)
	uint32_t flags;
	int32_t mask;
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

// An external structure that holds a pointer and an array of them.
struct fixture_linked {
	uint32_t value;
	struct fixture_target *target;
	struct fixture_target *targets[2];
};

struct fixture_link_holder {
	struct fixture_linked linked;
};

// An external structure with a packed field.
struct __attribute__((packed)) fixture_record {
	uint8_t tag;
	uint32_t word;
};

// The variant build of a signed field makes the enumeration signed at the
// same size; another gives an enumerator another value at the same size
// and sign.
enum fixture_kind {
#ifdef FIXTURE_SIGNED
	FIXTURE_KIND_NONE = -1,
#endif
#ifdef FIXTURE_RENUMBERED
	FIXTURE_KIND_FIRST = 2,
#else
	FIXTURE_KIND_FIRST = 1,
#endif
};

// An external structure with an array, an atomic, a structure held by
// value, an enumeration and a flexible array.
struct fixture_varied {
	uint16_t pairs[2];
	_Atomic uint32_t counter;
	struct fixture_record record;
	enum fixture_kind kind;
	uint64_t values[];
};

struct fixture_varied_holder {
	struct fixture_varied *varied;
};

int
main(void) {
	return 0;
}
