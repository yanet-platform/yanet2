#pragma once

#include "common/value.h"

// Query-side attribute for the IP-fragment condition.
//
// Holds the compacted value table mapping the two fragment regions
// (non-fragment / fragment) to their rule-set identifiers.
//
// The struct is embedded by value in a consumer classifier, and the table
// dies with the consumer.
struct classify_attr_ipfrag {
	struct value_table value_table;
};
