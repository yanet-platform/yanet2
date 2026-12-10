#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#define L3B_NAME_MAX 255u

struct l3b_name {
	char bytes[L3B_NAME_MAX + 1];
};

_Static_assert(sizeof(struct l3b_name) == 256, "l3b name size");

/* Store the exact F01 bytes before publishing an immutable record. */
static inline bool
l3b_name_set(struct l3b_name *name, const uint8_t *bytes, size_t length) {
	if (name == NULL || bytes == NULL || length == 0 ||
	    length > L3B_NAME_MAX) {
		return false;
	}
	for (size_t idx = 0; idx < length; ++idx) {
		const uint8_t byte = bytes[idx];
		if ((byte < 'A' || byte > 'Z') && (byte < 'a' || byte > 'z') &&
		    (byte < '0' || byte > '9') && byte != '_' && byte != '-' &&
		    byte != '.') {
			return false;
		}
	}
	memmove(name->bytes, bytes, length);
	memset(name->bytes + length, 0, sizeof(name->bytes) - length);
	return true;
}
