// A definition of the external structure that disagrees with the one of
// the unit that holds it.

#include <stdint.h>

struct fixture_header {
	uint32_t flags;
};

void
fixture_disagree(struct fixture_header *header) {
	header->flags = 0;
}
