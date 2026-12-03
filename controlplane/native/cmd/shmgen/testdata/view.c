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
