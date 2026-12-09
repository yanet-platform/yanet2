package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../

#include <stdbool.h>
#include <stdint.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>
#include "modules/l3b/dataplane/l3b_backing_linux.h"
#include "modules/l3b/dataplane/l3b_layout.h"
#include "modules/l3b/dataplane/l3b_publisher_v2_ready.h"

// Write the rows a live composition would write into an already claimed
// roster.
//
// Every row here stands for a worker that started and did not drain, so the
// control plane sees the same composition the dataplane publishes; nothing is
// written outside the claimed block, and the header has to name this exact
// launch before a row is written.
static bool
publisher_v2_mark_rows(
	int fd, uint64_t offset, uint64_t extent, uint64_t epoch,
	uint64_t incarnation, uint32_t workers
) {
	struct stat status;
	if (fstat(fd, &status) != 0 || status.st_size < 0) {
		return false;
	}
	const size_t bytes = (size_t)status.st_size;
	const uint64_t needed = l3b_publisher_v2_roster_bytes(workers);
	if (workers == 0 || extent < needed || offset > bytes ||
	    needed > bytes - offset) {
		return false;
	}
	void *base = l3b_backing_map(fd, bytes);
	if (base == MAP_FAILED) {
		return false;
	}
	struct l3b_publisher_v2_roster *roster =
		(void *)((char *)base + offset);
	uint32_t declared = 0;
	if (!l3b_publisher_v2_roster_names(
		    roster, extent, epoch, incarnation, &declared
	    ) ||
	    declared != workers) {
		munmap(base, bytes);
		return false;
	}
	for (uint32_t worker = 0; worker < workers; ++worker) {
		l3b_publisher_v2_roster_started(
			roster, workers, worker, worker + 1
		);
	}
	const bool unmapped = munmap(base, bytes) == 0;

	return unmapped;
}
*/
import "C"

import (
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// DataplaneRosterBytes returns the block-7 extent computed by the dataplane's own
// header.
//
// It is the C arithmetic a test compares the Go profile against, so a size
// regression cannot hide behind a second Go helper that repeats the same mistake.
func DataplaneRosterBytes(workers uint32) uint64 {
	return uint64(C.l3b_publisher_v2_roster_bytes(C.uint32_t(workers)))
}

// MarkPublisherV2Ready claims the block-7 roster as the dataplane participant
// and writes one row per worker, the way the dataplane does once its workers
// entered their loops.
//
// The claim is the production claim performed by the participant, so the block
// is prepared exactly as the real dataplane prepares it; this function only adds
// the rows a live composition would write. The block extent comes from the
// profile, not from a scan of the block data.
func MarkPublisherV2Ready(
	participant *authority.InstanceParticipant,
	profile *authority.InstanceProfile, fd uintptr, epoch, incarnation uint64,
	workers uint32,
) bool {
	offset, extent, ok := profile.BlockExtent(authority.PublisherV2ReadyBlock)
	if !ok {
		return false
	}
	if err := participant.ClaimPublisherV2Roster(epoch, workers); err != nil {
		return false
	}

	return bool(C.publisher_v2_mark_rows(
		C.int(fd), C.uint64_t(offset), C.uint64_t(extent),
		C.uint64_t(epoch), C.uint64_t(incarnation), C.uint32_t(workers),
	))
}
