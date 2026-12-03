#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>

#include "common/sha256.h"
#include "config.h"

/* Verify the sealed worker-assignment manifest against this configuration.
 *
 * The dataplane does not trust the manifest it was handed: it re-encodes the
 * prefix with the same C encoder the supervisor ran, byte-compares that prefix
 * and verifies the sealed SHA-256 trailer over it. The supervisor remains the
 * only producer of the authoritative digest; this proves the bytes agree.
 *
 * On success the trailer digest is written to digest (SHA256_BYTES).
 */
bool
l3b_assignment_manifest_verify(
	const struct dataplane_config *config,
	const uint8_t *manifest,
	size_t length,
	uint8_t digest[SHA256_BYTES]
);

/* Prove that fd is a sealed read-only input of exactly expected_bytes.
 *
 * A descriptor is not trusted because the supervisor passed it: the dataplane
 * checks the type, the access mode, the seals and the exact size before it
 * reads or allocates anything. expected_bytes == 0 means "any nonzero size",
 * which is only used for the configuration stream, whose length is the file's
 * own.
 */
bool
l3b_sealed_input(int fd, uint32_t expected_bytes, uint32_t *size);

/* Read exactly one manifest of the expected length from fd.
 *
 * The returned buffer is malloc'd and belongs to the caller. A short read, an
 * extra byte or a length that does not match the configuration is a refusal: a
 * partially read manifest is not a manifest.
 */
bool
l3b_assignment_manifest_read(int fd, uint32_t total_bytes, uint8_t **manifest);

/* Write the one fixed acknowledgement line carrying the trailer digest. */
bool
l3b_assignment_manifest_ack(int fd, const uint8_t digest[SHA256_BYTES]);

/* The exact line prefix the acknowledgement carries. */
#define L3B_ASSIGNMENT_ACK_PREFIX "YANET_L3B_ASSIGNMENT_MANIFEST "
