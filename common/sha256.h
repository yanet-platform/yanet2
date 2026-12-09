#pragma once

#include <stddef.h>
#include <stdint.h>
#include <string.h>

/* SHA-256, FIPS 180-4.
 *
 * Header-only like the rest of common/: the dataplane verifies the sealed
 * assignment-manifest trailer over bytes it just re-encoded, so it needs the
 * same digest the Go supervisor computed. The supervisor stays the only
 * producer of the authoritative value; this is a verifier. */

#define SHA256_BYTES 32u
#define SHA256_BLOCK_BYTES 64u

struct sha256_state {
	uint32_t h[8];
	uint64_t length;
	uint8_t block[SHA256_BLOCK_BYTES];
	size_t used;
};

static inline uint32_t
sha256_rotr(uint32_t value, unsigned bits) {
	return (value >> bits) | (value << (32 - bits));
}

static inline uint32_t
sha256_load_be32(const uint8_t *bytes) {
	return ((uint32_t)bytes[0] << 24) | ((uint32_t)bytes[1] << 16) |
	       ((uint32_t)bytes[2] << 8) | (uint32_t)bytes[3];
}

static inline void
sha256_store_be32(uint8_t *bytes, uint32_t value) {
	bytes[0] = (uint8_t)(value >> 24);
	bytes[1] = (uint8_t)(value >> 16);
	bytes[2] = (uint8_t)(value >> 8);
	bytes[3] = (uint8_t)value;
}

static inline void
sha256_compress(struct sha256_state *state, const uint8_t *block) {
	static const uint32_t k[64] = {
		0x428a2f98u, 0x71374491u, 0xb5c0fbcfu, 0xe9b5dba5u, 0x3956c25bu,
		0x59f111f1u, 0x923f82a4u, 0xab1c5ed5u, 0xd807aa98u, 0x12835b01u,
		0x243185beu, 0x550c7dc3u, 0x72be5d74u, 0x80deb1feu, 0x9bdc06a7u,
		0xc19bf174u, 0xe49b69c1u, 0xefbe4786u, 0x0fc19dc6u, 0x240ca1ccu,
		0x2de92c6fu, 0x4a7484aau, 0x5cb0a9dcu, 0x76f988dau, 0x983e5152u,
		0xa831c66du, 0xb00327c8u, 0xbf597fc7u, 0xc6e00bf3u, 0xd5a79147u,
		0x06ca6351u, 0x14292967u, 0x27b70a85u, 0x2e1b2138u, 0x4d2c6dfcu,
		0x53380d13u, 0x650a7354u, 0x766a0abbu, 0x81c2c92eu, 0x92722c85u,
		0xa2bfe8a1u, 0xa81a664bu, 0xc24b8b70u, 0xc76c51a3u, 0xd192e819u,
		0xd6990624u, 0xf40e3585u, 0x106aa070u, 0x19a4c116u, 0x1e376c08u,
		0x2748774cu, 0x34b0bcb5u, 0x391c0cb3u, 0x4ed8aa4au, 0x5b9cca4fu,
		0x682e6ff3u, 0x748f82eeu, 0x78a5636fu, 0x84c87814u, 0x8cc70208u,
		0x90befffau, 0xa4506cebu, 0xbef9a3f7u, 0xc67178f2u,
	};
	uint32_t w[64];
	for (size_t index = 0; index < 16; ++index) {
		w[index] = sha256_load_be32(block + index * 4);
	}
	for (size_t index = 16; index < 64; ++index) {
		const uint32_t s0 = sha256_rotr(w[index - 15], 7) ^
				    sha256_rotr(w[index - 15], 18) ^
				    (w[index - 15] >> 3);
		const uint32_t s1 = sha256_rotr(w[index - 2], 17) ^
				    sha256_rotr(w[index - 2], 19) ^
				    (w[index - 2] >> 10);
		w[index] = w[index - 16] + s0 + w[index - 7] + s1;
	}
	uint32_t a = state->h[0], b = state->h[1], c = state->h[2],
		 d = state->h[3], e = state->h[4], f = state->h[5],
		 g = state->h[6], h = state->h[7];
	for (size_t index = 0; index < 64; ++index) {
		const uint32_t s1 = sha256_rotr(e, 6) ^ sha256_rotr(e, 11) ^
				    sha256_rotr(e, 25);
		const uint32_t ch = (e & f) ^ (~e & g);
		const uint32_t temp1 = h + s1 + ch + k[index] + w[index];
		const uint32_t s0 = sha256_rotr(a, 2) ^ sha256_rotr(a, 13) ^
				    sha256_rotr(a, 22);
		const uint32_t maj = (a & b) ^ (a & c) ^ (b & c);
		const uint32_t temp2 = s0 + maj;
		h = g;
		g = f;
		f = e;
		e = d + temp1;
		d = c;
		c = b;
		b = a;
		a = temp1 + temp2;
	}
	state->h[0] += a;
	state->h[1] += b;
	state->h[2] += c;
	state->h[3] += d;
	state->h[4] += e;
	state->h[5] += f;
	state->h[6] += g;
	state->h[7] += h;
}

static inline void
sha256_init(struct sha256_state *state) {
	state->h[0] = 0x6a09e667u;
	state->h[1] = 0xbb67ae85u;
	state->h[2] = 0x3c6ef372u;
	state->h[3] = 0xa54ff53au;
	state->h[4] = 0x510e527fu;
	state->h[5] = 0x9b05688cu;
	state->h[6] = 0x1f83d9abu;
	state->h[7] = 0x5be0cd19u;
	state->length = 0;
	state->used = 0;
}

static inline void
sha256_update(struct sha256_state *state, const void *data, size_t length) {
	const uint8_t *bytes = (const uint8_t *)data;
	state->length += length;
	while (length > 0) {
		const size_t take = SHA256_BLOCK_BYTES - state->used;
		const size_t step = length < take ? length : take;
		memcpy(state->block + state->used, bytes, step);
		state->used += step;
		bytes += step;
		length -= step;
		if (state->used == SHA256_BLOCK_BYTES) {
			sha256_compress(state, state->block);
			state->used = 0;
		}
	}
}

static inline void
sha256_final(struct sha256_state *state, uint8_t out[SHA256_BYTES]) {
	const uint64_t bits = state->length * 8;
	const uint8_t marker = 0x80u;
	sha256_update(state, &marker, 1);
	const uint8_t zero = 0;
	while (state->used != 56) {
		sha256_update(state, &zero, 1);
	}
	uint8_t length_bytes[8];
	for (size_t index = 0; index < 8; ++index) {
		length_bytes[index] = (uint8_t)(bits >> (56 - index * 8));
	}
	sha256_update(state, length_bytes, sizeof(length_bytes));
	for (size_t index = 0; index < 8; ++index) {
		sha256_store_be32(out + index * 4, state->h[index]);
	}
}

static inline void
sha256_digest(const void *data, size_t length, uint8_t out[SHA256_BYTES]) {
	struct sha256_state state;
	sha256_init(&state);
	sha256_update(&state, data, length);
	sha256_final(&state, out);
}
