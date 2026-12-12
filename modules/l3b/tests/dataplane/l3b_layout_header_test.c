// Verifies that attachment rejects an unpublished header and that resolution
// rejects requests outside the selected region.

#include <assert.h>

#include "modules/l3b/dataplane/l3b_layout.h"

int
main(void) {
	const size_t start = sizeof(struct l3b_layout_header);
	struct {
		struct l3b_layout_header header;
		uint8_t payload[40];
	} mapping = {0};
	const struct l3b_layout_spec expected = {
		.instance = 1,
		.digest = {1},
		.authority = {start, 8},
		.roster = {start + 8, 8},
		.pools = {start + 16, 16},
	};
	struct l3b_layout_spec wrong_geometry = expected;
	wrong_geometry.roster.offset = start;
	assert(l3b_layout_begin(&mapping, sizeof(mapping), &wrong_geometry) ==
	       NULL);
	struct l3b_layout_header *header =
		l3b_layout_begin(&mapping, sizeof(mapping), &expected);
	assert(header != NULL);
	assert(l3b_layout_attach(&mapping, sizeof(mapping), &expected) == NULL);
	assert(l3b_layout_publish_ready(header));
	assert(l3b_layout_attach(&mapping, sizeof(mapping), &expected) == header
	);
	assert(l3b_layout_attach(&mapping, sizeof(mapping) - 1, &expected) ==
	       NULL);
	assert(l3b_layout_attach(&mapping, start + 31, &expected) == NULL);
	assert(l3b_layout_attach(&mapping, sizeof(mapping), &wrong_geometry) ==
	       NULL);
	struct l3b_layout_spec wrong_digest = expected;
	wrong_digest.digest[0]++;
	assert(l3b_layout_attach(&mapping, sizeof(mapping), &wrong_digest) ==
	       NULL);
	assert(l3b_layout_resolve(header, L3B_LAYOUT_AUTHORITY, start, 8, 8) ==
	       mapping.payload);
	assert(l3b_layout_resolve(header, L3B_LAYOUT_AUTHORITY, start, 9, 8) ==
	       NULL);
	assert(l3b_layout_resolve(
		       header, L3B_LAYOUT_AUTHORITY, start + 1, 1, 8
	       ) == NULL);
	return 0;
}
