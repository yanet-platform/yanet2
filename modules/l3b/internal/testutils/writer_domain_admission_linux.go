package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../

#include <stdbool.h>
#include <stdint.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>
#include "modules/l3b/dataplane/l3b_backing_linux.h"
#include "modules/l3b/dataplane/l3b_instance.h"
#include "modules/l3b/dataplane/l3b_layout.h"
#include "modules/l3b/dataplane/l3b_writer.h"

// Map the file again and hand back the base and its length.
static void *
publisher_v2_map(int fd, size_t *bytes) {
	struct stat status;
	if (fstat(fd, &status) != 0 || status.st_size < 0) {
		return MAP_FAILED;
	}
	*bytes = (size_t)status.st_size;
	return l3b_backing_map(fd, *bytes);
}

// Resolve the writer domain of one exact block extent.
//
// The extent comes from the locally built profile (block 12), never from a scan
// of the block data, and the arena has to name the writer role and format before
// its domain is read.
static struct l3b_writer_domain_v1 *
publisher_v2_writer_domain(
	void *base, size_t bytes, uint64_t offset, uint64_t extent,
	uint64_t epoch, uint64_t incarnation
) {
	if (base == NULL || extent == 0 || offset > bytes ||
	    extent > bytes - offset) {
		return NULL;
	}
	struct l3b_role_arena *arena = (void *)((char *)base + offset);
	if (arena->format != L3B_WRITER_ARENA_FORMAT ||
	    arena->role != L3B_WRITER_ARENA_ROLE || arena->bytes != extent) {
		return NULL;
	}
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation) {
		return NULL;
	}

	return domain;
}

static bool
publisher_v2_word(
	int fd, uint64_t offset, uint64_t extent, uint64_t epoch,
	uint64_t incarnation, uint64_t word, bool write, uint64_t *read_out
) {
	size_t bytes = 0;
	void *base = publisher_v2_map(fd, &bytes);
	if (base == MAP_FAILED) {
		return false;
	}
	struct l3b_writer_domain_v1 *domain = publisher_v2_writer_domain(
		base, bytes, offset, extent, epoch, incarnation
	);
	if (domain == NULL) {
		munmap(base, bytes);
		return false;
	}
	bool ok = true;
	if (write) {
		__atomic_store_n(&domain->record.state, word, __ATOMIC_SEQ_CST);
	} else {
		*read_out = __atomic_load_n(
			&domain->record.state, __ATOMIC_SEQ_CST
		);
	}
	if (munmap(base, bytes) != 0) {
		ok = false;
	}

	return ok;
}

// Read one roster slot out of the authority extent.
static bool
publisher_v2_enrollment(
	int fd, uint32_t slot, uint64_t *held_epoch, uint64_t *incarnation
) {
	size_t bytes = 0;
	void *base = publisher_v2_map(fd, &bytes);
	if (base == MAP_FAILED) {
		return false;
	}
	struct l3b_layout_header *header = base;
	const uint64_t slots_offset =
		header->authority.offset +
		sizeof(struct l3b_instance_authority);
	const uint64_t needed =
		(uint64_t)(slot + 1) * sizeof(struct l3b_enrollment_slot);
	if (header->authority.bytes <
		    sizeof(struct l3b_instance_authority) ||
	    needed > header->authority.bytes -
			     sizeof(struct l3b_instance_authority) ||
	    slots_offset > bytes || needed > bytes - slots_offset) {
		munmap(base, bytes);
		return false;
	}
	struct l3b_enrollment_slot *cell =
		(void *)((char *)base + slots_offset +
			 (uint64_t)slot * sizeof(*cell));
	*held_epoch =
		__atomic_load_n(&cell->held_epoch, __ATOMIC_SEQ_CST);
	*incarnation =
		__atomic_load_n(&cell->incarnation, __ATOMIC_SEQ_CST);
	const bool unmapped = munmap(base, bytes) == 0;

	return unmapped;
}
*/
import "C"

import (
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// SetWriterDomainAdmission stores an exact admission word in the block-12 writer
// domain of the backing behind fd.
//
// The block extent comes from the profile the backing was launched with, so the
// write lands on the domain that profile reserved rather than on a block found by
// scanning. This exists to produce a word no code path writes; it is not a
// production write path.
func SetWriterDomainAdmission(
	profile *authority.InstanceProfile, fd uintptr, epoch, incarnation, word uint64,
) bool {
	offset, extent, ok := profile.BlockExtent(authority.PublisherV2WriterBlock)
	if !ok {
		return false
	}
	var ignored C.uint64_t

	return bool(C.publisher_v2_word(
		C.int(fd), C.uint64_t(offset), C.uint64_t(extent),
		C.uint64_t(epoch), C.uint64_t(incarnation), C.uint64_t(word), true,
		&ignored,
	))
}

// ReadWriterDomainAdmission reads the exact admission word of the same domain.
func ReadWriterDomainAdmission(
	profile *authority.InstanceProfile, fd uintptr, epoch, incarnation uint64,
) (uint64, bool) {
	offset, extent, ok := profile.BlockExtent(authority.PublisherV2WriterBlock)
	if !ok {
		return 0, false
	}
	var word C.uint64_t
	if !bool(C.publisher_v2_word(
		C.int(fd), C.uint64_t(offset), C.uint64_t(extent),
		C.uint64_t(epoch), C.uint64_t(incarnation), 0, false, &word,
	)) {
		return 0, false
	}

	return uint64(word), true
}

// ReadEnrollment reads one roster slot from the backing behind fd.
//
// The slot array follows the fixed instance authority inside the authority
// extent, so the read addresses the roster itself rather than a block of data.
func ReadEnrollment(fd uintptr, slot uint32) (uint64, uint64, bool) {
	var held, incarnation C.uint64_t
	if !bool(C.publisher_v2_enrollment(
		C.int(fd), C.uint32_t(slot), &held, &incarnation,
	)) {
		return 0, 0, false
	}

	return uint64(held), uint64(incarnation), true
}
