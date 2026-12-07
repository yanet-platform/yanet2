package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include <stdlib.h>
#include <time.h>
#include "modules/l3b/dataplane/l3b_catalogue.h"
#include "modules/l3b/dataplane/l3b_writer.h"

struct block12_fixture {
	struct l3b_role_arena *arena;
	unsigned long bytes;
};

static struct block12_fixture *block12_fixture_new(
	unsigned long bytes,
	const struct l3b_block12_capacity *capacity
) {
	struct block12_fixture *fixture = calloc(1, sizeof(*fixture));
	if (fixture == NULL) {
		return NULL;
	}
	fixture->arena = calloc(1, bytes);
	if (fixture->arena == NULL) {
		free(fixture);
		return NULL;
	}
	fixture->bytes = bytes;
	struct l3b_pool_claim claim = {0};
	claim.allocation.location = 1;
	claim.allocation.identity = 1;
	if (!l3b_role_arena_init(
		    fixture->arena, &claim, L3B_WRITER_ARENA_ROLE,
		    L3B_WRITER_ARENA_FORMAT, bytes
	    ) ||
	    !l3b_writer_domain_init(fixture->arena, 17, 12, capacity)) {
		free(fixture->arena);
		free(fixture);
		return NULL;
	}

	return fixture;
}

static void block12_fixture_free(struct block12_fixture *fixture) {
	if (fixture == NULL) {
		return;
	}
	free(fixture->arena);
	free(fixture);
}

static int block12_fixture_resolves(struct block12_fixture *fixture) {
	return l3b_writer_domain(fixture->arena) != NULL ? 1 : 0;
}

static void block12_fixture_shift_append(
	struct block12_fixture *fixture, long delta
) {
	fixture->arena->append_offset += delta;
}

static unsigned long block12_fixture_health_capacity(
	struct block12_fixture *fixture
) {
	const struct l3b_writer_domain_v1 *domain =
		l3b_writer_domain(fixture->arena);
	if (domain == NULL) {
		return 0;
	}

	return (unsigned long)domain->health_obligations;
}

static int block12_fixture_admit(struct block12_fixture *fixture) {
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(fixture->arena);

	return l3b_writer_admit(domain) ? 1 : 0;
}

static int block12_fixture_close(struct block12_fixture *fixture) {
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(fixture->arena);

	return l3b_writer_close_admission(domain) ? 1 : 0;
}

static int block12_fixture_bind_head(
	struct block12_fixture *fixture, uint64_t index, uint64_t incarnation
) {
	return l3b_target_head_bind(fixture->arena, l3b_writer_domain(fixture->arena),
		index, incarnation);
}

static int block12_fixture_publish_head(
	struct block12_fixture *fixture, unsigned long index,
	unsigned long incarnation, unsigned long location, unsigned long identity
) {
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(fixture->arena);
	struct l3b_allocation_ref target = {0};
	target.location = location;
	target.identity = identity;

	return l3b_target_head_publish(
		       fixture->arena, domain, index, incarnation, target,
		       L3B_TARGET_HEAD_ACTIVE
	       )
		       ? 1
		       : 0;
}

static int block12_fixture_commit_health(
	struct block12_fixture *fixture, unsigned long kind, unsigned long index,
	unsigned long activation, unsigned long sequence
) {
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(fixture->arena);
	struct l3b_allocation_ref parent = {0};
	parent.location = 1;
	parent.identity = 2;

	return l3b_health_commit(
		       fixture->arena, domain, kind, index, activation, sequence,
		       7, 1, 0, parent
	       )
		       ? 1
		       : 0;
}

static int block12_fixture_issue_permit(struct block12_fixture *fixture) {
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(fixture->arena);
	if (domain == NULL) {
		return 0;
	}
	struct l3b_accepted_name name = {0};
	name.length = 1;
	name.bytes[0] = 'a';
	uint8_t entropy[L3B_PERMIT_ENTROPY_BYTES] = {0};
	uint8_t token[L3B_PERMIT_TOKEN_BYTES] = {0};

	return l3b_permit_issue_at(
		       fixture->arena, domain, domain->epoch, 5, 6,
		       L3B_CATALOGUE_SERVICE, &name, 0, 0,
		       (uint64_t)time(NULL) * 1000, entropy, token
	       ) == L3B_PERMIT_ISSUED
		       ? 1
		       : 0;
}
*/
import "C"

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Block12Fixture is one heap block-12 arena used to exercise the layout
// contract without a mapped instance. It lives in the test helpers because the
// production package must keep a single sizing path.
type Block12Fixture struct {
	native *C.struct_block12_fixture
}

// NewBlock12Fixture allocates and initializes block 12 for the capacity.
func NewBlock12Fixture(bytes uint64, capacity authority.Block12Capacity) *Block12Fixture {
	native := C.struct_l3b_block12_capacity{
		permit_capacity:    C.uint64_t(capacity.Permits),
		mutation_slots:     C.uint64_t(capacity.MutationSlots),
		target_heads:       C.uint64_t(capacity.TargetHeads),
		health_assignments: C.uint64_t(capacity.HealthAssignments),
		health_streams:     C.uint64_t(capacity.HealthStreams),
		health_checkers:    C.uint64_t(capacity.HealthCheckers),
		health_outcomes:    C.uint64_t(capacity.HealthOutcomes),
		health_obligations: C.uint64_t(capacity.HealthObligations),
	}
	fixture := C.block12_fixture_new(C.ulong(bytes), &native)
	if fixture == nil {
		return nil
	}

	return &Block12Fixture{native: fixture}
}

// Close releases the fixture.
func (m *Block12Fixture) Close() {
	C.block12_fixture_free(m.native)
}

// Resolves reports whether the domain accepts the current append cursor.
func (m *Block12Fixture) Resolves() bool {
	return C.block12_fixture_resolves(m.native) == 1
}

// ShiftAppend moves the append cursor to exercise the resolution bound.
func (m *Block12Fixture) ShiftAppend(delta int64) {
	C.block12_fixture_shift_append(m.native, C.long(delta))
}

// HealthObligations reports the capacity recorded by the health header.
func (m *Block12Fixture) HealthObligations() uint64 {
	return uint64(C.block12_fixture_health_capacity(m.native))
}

// Admit opens the writer domain for the working paths.
func (m *Block12Fixture) Admit() bool {
	return C.block12_fixture_admit(m.native) == 1
}

// CloseAdmission closes it again.
func (m *Block12Fixture) CloseAdmission() bool {
	return C.block12_fixture_close(m.native) == 1
}

// BindTargetHead reserves a pristine head without publishing a target.
func (m *Block12Fixture) BindTargetHead(index, incarnation uint64) bool {
	return C.block12_fixture_bind_head(m.native, C.uint64_t(index), C.uint64_t(incarnation)) == 1
}

// PublishTargetHead attempts one working-path publication.
func (m *Block12Fixture) PublishTargetHead(index, incarnation, location, identity uint64) bool {
	return C.block12_fixture_publish_head(
		m.native, C.ulong(index), C.ulong(incarnation), C.ulong(location), C.ulong(identity),
	) == 1
}

// CommitHealth attempts one health record commit.
func (m *Block12Fixture) CommitHealth(kind, index, activation, sequence uint64) bool {
	return C.block12_fixture_commit_health(
		m.native, C.ulong(kind), C.ulong(index), C.ulong(activation), C.ulong(sequence),
	) == 1
}

// IssuePermit attempts one grant issuance.
func (m *Block12Fixture) IssuePermit() bool {
	return C.block12_fixture_issue_permit(m.native) == 1
}

// Snapshot copies the whole block so a caller can prove inertness.
func (m *Block12Fixture) Snapshot() []byte {
	return C.GoBytes(unsafe.Pointer(m.native.arena), C.int(m.native.bytes))
}
