#pragma once

#include "common/value.h"

/*
 * Class line over a small integer domain, embedded by value in a
 * consumer classifier, and the line dies with the consumer.
 *
 * One instantiation covers one attribute whose definition area is a
 * dense value domain - the vlan identifiers, the IP protocol numbers,
 * the transport specific byte beside its absent mark.
 */
struct classify_attr_line {
	struct vline line;
};
