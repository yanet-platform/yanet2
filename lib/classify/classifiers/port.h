#pragma once

#include "common/value.h"

/*
 * Port classifier: the class line over the 16 bit port domain.
 *
 * The struct is embedded by value in a consumer classifier, and the line
 * dies with the consumer.
 */
struct classify_attr_port {
	struct vline line;
};
