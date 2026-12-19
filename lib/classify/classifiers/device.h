#pragma once

#include "common/value.h"

/*
 * Device classifier: the class line indexed by the module device
 * identifier.
 *
 * The struct is embedded by value in a consumer classifier, and the class
 * line dies with the consumer.
 */
struct classify_attr_device {
	struct vline line;
};
