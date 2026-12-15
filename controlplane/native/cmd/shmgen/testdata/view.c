// A structure the generator turns into a view.

#include <stdint.h>

struct fixture_view {
	uint32_t count;
	uint64_t total;
	struct fixture_view *next;
};

struct fixture_bits {
	uint8_t lead;
	unsigned first : 3;
	unsigned second : 10;
	unsigned last : 1;
	uint8_t tail;
};

struct fixture_high_bits {
	unsigned : 30;
	unsigned high : 2;
};

struct fixture_anonymous_union {
	uint64_t leading;
	union {
		uint64_t scalar;
		uint32_t pair[2];
	};
};

// A union of an unnamed structure and the raw words of its bytes, as code
// writes them at once, with a bit-field inside the structure.
struct fixture_aliased_union {
	uint32_t leading;
	union {
		uint64_t words[3];
		struct {
			uint16_t offset;
			uint16_t count;
			unsigned flag : 3;
			void *target;
		};
	};
	uint32_t trailing;
};

// Members whose names give one Go name, each of an unnamed structure.
struct fixture_alike_members {
	struct {
		uint32_t x;
	} a_b;
	struct {
		uint64_t y;
	} aB;
};

int
main(void) {
	return 0;
}
