#include "assignment_manifest.h"

#include <errno.h>
#include <fcntl.h>
#include <stdlib.h>
#include <sys/stat.h>
#include <string.h>
#include <unistd.h>

/* Compile-time proof that the shared digest size is the one the format names. */
_Static_assert(SHA256_BYTES == L3B_WORKER_ASSIGNMENT_TRAILER_BYTES, "trailer");

bool
l3b_sealed_input(int fd, uint32_t expected_bytes, uint32_t *size) {
	if (fd < 0) {
		return false;
	}
	struct stat status;
	if (fstat(fd, &status) != 0 || !S_ISREG(status.st_mode) ||
	    status.st_size < 0 || (uint64_t)status.st_size > UINT32_MAX) {
		return false;
	}
	const int flags = fcntl(fd, F_GETFL);
	if (flags < 0 || (flags & O_ACCMODE) != O_RDONLY) {
		return false;
	}
	const int seals = fcntl(fd, F_GET_SEALS);
	const int required =
		F_SEAL_SEAL | F_SEAL_SHRINK | F_SEAL_GROW | F_SEAL_WRITE;
	if (seals < 0 || (seals & required) != required) {
		return false;
	}
	if (expected_bytes != 0 && (uint64_t)status.st_size != expected_bytes) {
		return false;
	}
	if (status.st_size == 0) {
		return false;
	}
	if (size != NULL) {
		*size = (uint32_t)status.st_size;
	}

	return true;
}

bool
l3b_assignment_manifest_verify(
	const struct dataplane_config *config,
	const uint8_t *manifest,
	size_t length,
	uint8_t digest[SHA256_BYTES]
) {
	uint32_t total = 0;
	if (config == NULL || manifest == NULL || digest == NULL ||
	    !dataplane_config_manifest_bytes(config, &total) ||
	    length != (size_t)total ||
	    length <= L3B_WORKER_ASSIGNMENT_TRAILER_BYTES) {
		return false;
	}
	const size_t prefix_length =
		length - L3B_WORKER_ASSIGNMENT_TRAILER_BYTES;
	// Re-encode the prefix with the sole encoder and compare the exact bytes.
	// A manifest produced by another binary, or by another config, cannot pass
	// this even if its own trailer is internally consistent.
	uint8_t *reencoded = NULL;
	size_t reencoded_length = 0;
	FILE *stream = open_memstream((char **)&reencoded, &reencoded_length);
	if (stream == NULL) {
		return false;
	}
	const int written =
		dataplane_config_write_manifest(stream, config);
	const int closed = fclose(stream);
	const bool exact = written == 0 && closed == 0 &&
			   reencoded != NULL &&
			   reencoded_length == prefix_length &&
			   memcmp(reencoded, manifest, prefix_length) == 0;
	free(reencoded);
	if (!exact) {
		return false;
	}
	sha256_digest(manifest, prefix_length, digest);

	return memcmp(digest, manifest + prefix_length, SHA256_BYTES) == 0;
}

bool
l3b_assignment_manifest_read(
	int fd, uint32_t total_bytes, uint8_t **manifest
) {
	if (manifest == NULL || total_bytes == 0 ||
	    !l3b_sealed_input(fd, total_bytes, NULL)) {
		return false;
	}
	uint8_t *bytes = (uint8_t *)malloc(total_bytes);
	if (bytes == NULL) {
		return false;
	}
	size_t filled = 0;
	while (filled < total_bytes) {
		const ssize_t step =
			read(fd, bytes + filled, (size_t)total_bytes - filled);
		if (step == 0) {
			free(bytes);
			return false;
		}
		if (step < 0) {
			if (errno == EINTR) {
				continue;
			}
			free(bytes);
			return false;
		}
		filled += (size_t)step;
	}
	// One more byte means the descriptor holds another manifest; refuse rather
	// than silently reading a prefix of it.
	uint8_t extra = 0;
	ssize_t step = 0;
	do {
		step = read(fd, &extra, 1);
	} while (step < 0 && errno == EINTR);
	if (step != 0) {
		free(bytes);
		return false;
	}
	*manifest = bytes;

	return true;
}

bool
l3b_assignment_manifest_ack(int fd, const uint8_t digest[SHA256_BYTES]) {
	if (fd < 0 || digest == NULL) {
		return false;
	}
	static const char hex[] = "0123456789abcdef";
	char line[sizeof(L3B_ASSIGNMENT_ACK_PREFIX) - 1 + 2 * SHA256_BYTES + 1];
	size_t at = 0;
	for (const char *prefix = L3B_ASSIGNMENT_ACK_PREFIX;
	     *prefix != '\0'; ++prefix) {
		line[at++] = *prefix;
	}
	for (size_t index = 0; index < SHA256_BYTES; ++index) {
		line[at++] = hex[digest[index] >> 4];
		line[at++] = hex[digest[index] & 0x0f];
	}
	line[at++] = '\n';

	size_t written = 0;
	while (written < at) {
		const ssize_t step = write(fd, line + written, at - written);
		if (step < 0) {
			if (errno == EINTR) {
				continue;
			}
			return false;
		}
		written += (size_t)step;
	}

	return true;
}
