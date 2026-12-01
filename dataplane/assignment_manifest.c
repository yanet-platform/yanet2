#include "assignment_manifest.h"

#include <errno.h>
#include <fcntl.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

#include "config.h"

struct sha256_state {
	uint32_t words[8];
	uint64_t bytes;
	uint8_t block[64];
	size_t used;
};

static const uint32_t sha256_rounds[64] = {
	0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1,
	0x923f82a4, 0xab1c5ed5, 0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3,
	0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174, 0xe49b69c1, 0xefbe4786,
	0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
	0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147,
	0x06ca6351, 0x14292967, 0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13,
	0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85, 0xa2bfe8a1, 0xa81a664b,
	0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
	0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a,
	0x5b9cca4f, 0x682e6ff3, 0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208,
	0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
};

static uint32_t
rotate_right(uint32_t value, unsigned bits) {
	return value >> bits | value << (32 - bits);
}

static uint32_t
load_be32(const uint8_t *input) {
	return (uint32_t)input[0] << 24 | (uint32_t)input[1] << 16 |
	       (uint32_t)input[2] << 8 | input[3];
}

static void
store_be32(uint8_t *output, uint32_t value) {
	output[0] = value >> 24;
	output[1] = value >> 16;
	output[2] = value >> 8;
	output[3] = value;
}

static void
sha256_transform(struct sha256_state *state, const uint8_t block[static 64]) {
	uint32_t schedule[64];
	for (size_t index = 0; index < 16; ++index) {
		schedule[index] = load_be32(block + 4 * index);
	}
	for (size_t index = 16; index < 64; ++index) {
		const uint32_t left = schedule[index - 15];
		const uint32_t right = schedule[index - 2];
		const uint32_t sigma0 = rotate_right(left, 7) ^
					rotate_right(left, 18) ^ (left >> 3);
		const uint32_t sigma1 = rotate_right(right, 17) ^
					rotate_right(right, 19) ^ (right >> 10);
		schedule[index] = schedule[index - 16] + sigma0 +
				  schedule[index - 7] + sigma1;
	}

	uint32_t a = state->words[0];
	uint32_t b = state->words[1];
	uint32_t c = state->words[2];
	uint32_t d = state->words[3];
	uint32_t e = state->words[4];
	uint32_t f = state->words[5];
	uint32_t g = state->words[6];
	uint32_t h = state->words[7];
	for (size_t index = 0; index < 64; ++index) {
		const uint32_t sum1 = rotate_right(e, 6) ^ rotate_right(e, 11) ^
				      rotate_right(e, 25);
		const uint32_t choice = (e & f) ^ (~e & g);
		const uint32_t first = h + sum1 + choice +
				       sha256_rounds[index] + schedule[index];
		const uint32_t sum0 = rotate_right(a, 2) ^ rotate_right(a, 13) ^
				      rotate_right(a, 22);
		const uint32_t majority = (a & b) ^ (a & c) ^ (b & c);
		const uint32_t second = sum0 + majority;
		h = g;
		g = f;
		f = e;
		e = d + first;
		d = c;
		c = b;
		b = a;
		a = first + second;
	}
	state->words[0] += a;
	state->words[1] += b;
	state->words[2] += c;
	state->words[3] += d;
	state->words[4] += e;
	state->words[5] += f;
	state->words[6] += g;
	state->words[7] += h;
}

static void
sha256_update(struct sha256_state *state, const uint8_t *input, size_t bytes) {
	state->bytes += bytes;
	while (bytes != 0) {
		const size_t available = sizeof(state->block) - state->used;
		const size_t copied = bytes < available ? bytes : available;
		memcpy(state->block + state->used, input, copied);
		state->used += copied;
		input += copied;
		bytes -= copied;
		if (state->used == sizeof(state->block)) {
			sha256_transform(state, state->block);
			state->used = 0;
		}
	}
}

static void
sha256(const uint8_t *input, size_t bytes, uint8_t output[static 32]) {
	struct sha256_state state = {
		.words = {
			0x6a09e667,
			0xbb67ae85,
			0x3c6ef372,
			0xa54ff53a,
			0x510e527f,
			0x9b05688c,
			0x1f83d9ab,
			0x5be0cd19
		},
	};
	sha256_update(&state, input, bytes);
	const uint64_t bits = state.bytes * 8;
	state.block[state.used++] = 0x80;
	if (state.used > 56) {
		memset(state.block + state.used,
		       0,
		       sizeof(state.block) - state.used);
		sha256_transform(&state, state.block);
		state.used = 0;
	}
	memset(state.block + state.used, 0, 56 - state.used);
	for (size_t index = 0; index < 8; ++index) {
		state.block[63 - index] = bits >> (8 * index);
	}
	sha256_transform(&state, state.block);
	for (size_t index = 0; index < 8; ++index) {
		store_be32(output + 4 * index, state.words[index]);
	}
}

int
dataplane_worker_assignment_manifest_match(
	const struct dataplane_config *config,
	int descriptor,
	uint8_t digest[static 32]
) {
	struct stat info;
	const int required_seals =
		F_SEAL_GROW | F_SEAL_SHRINK | F_SEAL_WRITE | F_SEAL_SEAL;
	const int seals = descriptor < 0 ? -1 : fcntl(descriptor, F_GET_SEALS);
	if (descriptor < 0 || fstat(descriptor, &info) != 0 ||
	    info.st_size <= 0 ||
	    info.st_size > DATAPLANE_WORKER_ASSIGNMENT_MANIFEST_MAX_BYTES ||
	    !S_ISREG(info.st_mode) || seals < 0 ||
	    (seals & required_seals) != required_seals) {
		return -1;
	}
	uint8_t *manifest = mmap(
		NULL, (size_t)info.st_size, PROT_READ, MAP_SHARED, descriptor, 0
	);
	if (manifest == MAP_FAILED) {
		return -1;
	}
	uint8_t *prefix = NULL;
	uint32_t prefix_bytes = 0;
	int result = -1;
	if (dataplane_config_encode_worker_assignment_manifest_prefix(
		    config, &prefix, &prefix_bytes
	    ) == 0 &&
	    info.st_size ==
		    (off_t)(prefix_bytes +
			    DATAPLANE_WORKER_ASSIGNMENT_MANIFEST_DIGEST_BYTES) &&
	    memcmp(manifest, prefix, prefix_bytes) == 0) {
		uint8_t computed
			[DATAPLANE_WORKER_ASSIGNMENT_MANIFEST_DIGEST_BYTES];
		sha256(prefix, prefix_bytes, computed);
		if (memcmp(computed,
			   manifest + prefix_bytes,
			   sizeof(computed)) == 0) {
			memcpy(digest, computed, sizeof(computed));
			result = 0;
		}
	}
	free(prefix);
	munmap(manifest, (size_t)info.st_size);
	return result;
}

int
dataplane_worker_assignment_manifest_acknowledge(
	int descriptor, const uint8_t digest[static 32]
) {
	static const char hexadecimal[] = "0123456789abcdef";
	char line[65];
	for (size_t index = 0; index < 32; ++index) {
		line[2 * index] = hexadecimal[digest[index] >> 4];
		line[2 * index + 1] = hexadecimal[digest[index] & 15];
	}
	line[64] = '\n';
	size_t written = 0;
	while (written < sizeof(line)) {
		const ssize_t bytes = write(
			descriptor, line + written, sizeof(line) - written
		);
		if (bytes < 0 && errno == EINTR) {
			continue;
		}
		if (bytes <= 0) {
			return -1;
		}
		written += (size_t)bytes;
	}
	return 0;
}
