#pragma once

#include "common/memory.h"
#include "lib/classify/classifiers/device.h"
#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/rule_table.h"

// Private fixture storage is never a production policy format.
struct retained_policy_fixture {
	uint64_t identity;
	uint64_t location;
	uint64_t extent_size;
	uint64_t frame_offset;
	uint64_t frame_size;
	uint64_t tags_offset;
	uint64_t tags_size;
	uint64_t targets_offset;
	uint32_t rule_count;
	uint32_t complete;
	struct block_allocator allocator;
	struct memory_context context;
	struct classify_attr_device device;
	struct vline decode;
	struct classify_attr_net4 source4;
	struct classify_attr_net4 destination4;
	struct rule_table rules4;
	struct classify_attr_net6 source6;
	struct classify_attr_net6 destination6;
	struct rule_table rules6;
};

enum native_layout_fixtures {
	native_layout_fixtures_retained_policy_complete = 1,
};
