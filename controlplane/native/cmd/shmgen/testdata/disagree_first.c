// One definition of a structure another unit of the binary defines
// differently.

#include <stdint.h>

struct fixture_shared {
	uint32_t first;
	uint32_t second;
};

typedef int fixture_word;

struct fixture_aliased {
	fixture_word value;
};

typedef char fixture_char;

struct fixture_character {
	fixture_char value;
};

struct fixture_bound {
	uint8_t prefix[1];
	unsigned : 0;
	unsigned flag : 2;
};

int
main(void) {
	return 0;
}
