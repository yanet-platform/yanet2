#pragma once

#include <errno.h>
#include <fcntl.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

#include "l3b_layout.h"

#define L3B_BACKING_SEALS (F_SEAL_GROW | F_SEAL_SHRINK | F_SEAL_SEAL)

/*
 * Create new zeroed storage without reopening or truncating an old instance.
 *
 * A lifetime owner must retain this descriptor across participant restarts.
 * The seals fix the size, not the contents; only trusted participants may
 * receive the descriptor. The caller owns it on success.
 */
static inline int
l3b_backing_create(size_t bytes) {
	if (bytes < sizeof(struct l3b_layout_header) || bytes > INT64_MAX) {
		errno = EINVAL;
		return -1;
	}
	int fd = memfd_create("yanet-l3b", MFD_CLOEXEC | MFD_ALLOW_SEALING);
	if (fd < 0) {
		return -1;
	}
	if (ftruncate(fd, (off_t)bytes) != 0 ||
	    fcntl(fd, F_ADD_SEALS, L3B_BACKING_SEALS) != 0) {
		int saved = errno;
		close(fd);
		errno = saved;
		return -1;
	}
	return fd;
}

/*
 * Map an exclusive bootstrap or a handed-off instance descriptor.
 *
 * The caller keeps the descriptor open through this call. Read seals before
 * checking the independently expected size, so a shrink cannot follow the
 * size check. Mapping alone grants no layout access or enrollment.
 */
static inline void *
l3b_backing_map(int fd, size_t expected_bytes) {
	if (expected_bytes < sizeof(struct l3b_layout_header) ||
	    expected_bytes > INT64_MAX) {
		errno = EINVAL;
		return MAP_FAILED;
	}
	int seals = fcntl(fd, F_GET_SEALS);
	if (seals < 0) {
		return MAP_FAILED;
	}
	if ((seals & L3B_BACKING_SEALS) != L3B_BACKING_SEALS) {
		errno = EINVAL;
		return MAP_FAILED;
	}
	struct stat stat;
	if (fstat(fd, &stat) != 0) {
		return MAP_FAILED;
	}
	if (!S_ISREG(stat.st_mode) || stat.st_size != (off_t)expected_bytes) {
		errno = EINVAL;
		return MAP_FAILED;
	}
	return mmap(
		NULL, expected_bytes, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0
	);
}

static inline const struct l3b_layout_header *
l3b_backing_attach(
	int fd, size_t expected_bytes, const struct l3b_layout_spec *expected
) {
	void *base = l3b_backing_map(fd, expected_bytes);
	if (base == MAP_FAILED) {
		return NULL;
	}
	const struct l3b_layout_header *layout =
		l3b_layout_attach(base, expected_bytes, expected);
	if (layout == NULL) {
		munmap(base, expected_bytes);
		errno = EINVAL;
	}
	return layout;
}
