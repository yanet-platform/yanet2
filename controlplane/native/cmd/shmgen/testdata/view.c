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

struct fixture_array_bits {
	uint64_t wide[2];
	unsigned flag : 2;
	uint8_t tail;
};

struct fixture_short_bits {
	uint8_t prefix[2];
	unsigned flag : 2;
};

struct fixture_atomic_bits {
	_Atomic(uint32_t) slots[1];
	unsigned flag : 1;
};

struct fixture_offset_bits {
	uint32_t lead;
	uint8_t prefix[2];
	unsigned flag : 2;
};

struct fixture_padded_bits {
	struct {
		uint8_t prefix[2];
		unsigned : 0;
		unsigned flag : 2;
	} nested[1];
};

struct fixture_marker_bits {
	uint64_t marker[0];
	unsigned : 1;
	unsigned flag : 2;
	uint8_t tail[];
};

#ifdef __DEC32_MANT_DIG__
// Decimal floats outside the requested views must not prevent generation.
struct fixture_unused_decimal {
	uint64_t wide[2];
	unsigned flag : 2;
	_Decimal32 decimal;
};

struct fixture_unused_decimal_array {
	_Decimal32 values[2];
	unsigned flag : 2;
};
#endif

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
