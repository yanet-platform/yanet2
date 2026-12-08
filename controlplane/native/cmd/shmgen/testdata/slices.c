// Structures of a relative pointer and a count named as slices, and
// structures shaped otherwise that a slice must not take.

#include <stdint.h>

struct fixture_bytes {
	uint8_t *data;
	uint64_t count;
};

struct fixture_item {
	uint32_t value;
	uint32_t flags;
};

struct fixture_items {
	struct fixture_item *data;
	uint64_t count;
};

struct fixture_frames {
	struct fixture_bytes *data;
	uint64_t count;
};

struct fixture_message {
	uint8_t op;
	struct fixture_bytes text;
	struct fixture_items items;
	struct fixture_frames frames;
};

// A slice of a structure that holds slices of the structure again.
struct fixture_node;

struct fixture_nodes {
	struct fixture_node *data;
	uint64_t count;
};

struct fixture_node {
	uint64_t key;
	struct fixture_nodes children;
};

struct fixture_signed_count {
	uint8_t *data;
	int64_t count;
};

// Sixteen bytes, as a slice, with a count of half a word.
struct fixture_narrow_count {
	uint8_t *data;
	uint32_t count;
};

struct fixture_count_first {
	uint64_t count;
	uint8_t *data;
};

struct fixture_untyped {
	void *data;
	uint64_t count;
};

struct fixture_renamed {
	uint8_t *items;
	uint64_t count;
};

struct fixture_extra_word {
	uint8_t *data;
	uint64_t count;
	uint64_t capacity;
};

struct fixture_self {
	struct fixture_self *data;
	uint64_t count;
};

struct fixture_first_of_pair;

struct fixture_second_of_pair {
	struct fixture_first_of_pair *data;
	uint64_t count;
};

struct fixture_first_of_pair {
	struct fixture_second_of_pair *data;
	uint64_t count;
};

// One holder per structure a slice must not take, so each is reached.
struct fixture_bad_slices {
	struct fixture_signed_count signed_count;
	struct fixture_narrow_count narrow_count;
	struct fixture_count_first count_first;
	struct fixture_untyped untyped;
	struct fixture_renamed renamed;
	struct fixture_extra_word extra_word;
	struct fixture_self self;
	struct fixture_first_of_pair pair;
};

int
main(void) {
	return 0;
}
