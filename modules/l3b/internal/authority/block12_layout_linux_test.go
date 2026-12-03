package authority_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// block12Capacity is one representative provisioned block 12.
func block12Capacity() authority.Block12Capacity {
	return authority.Block12Capacity{
		Permits:           16,
		MutationSlots:     4,
		TargetHeads:       8,
		HealthAssignments: 3,
		HealthStreams:     1,
		HealthCheckers:    6,
		HealthOutcomes:    4,
		HealthObligations: 2,
	}
}

// Test_Block12Layout_OneLayoutCoversEveryArray verifies that the journal, the
// target heads and the five health arrays are all inside the single canonical
// total: each provisioned unit moves the size by exactly its sealed record.
func Test_Block12Layout_OneLayoutCoversEveryArray(t *testing.T) {
	grant, slot, prefix, head, healthHeader, healthRecord, alignment := authority.Block12Sizes()

	require.Equal(t, uint64(176), grant)
	require.Equal(t, uint64(688), slot)
	require.Equal(t, uint64(80), head)
	require.Equal(t, uint64(88), healthRecord)

	capacity := block12Capacity()
	total, ok := authority.Block12Bytes(capacity)
	require.True(t, ok)
	require.NotZero(t, total)

	// Every array grows the layout by exactly one sealed record.
	step := func(mutate func(*authority.Block12Capacity)) uint64 {
		next := capacity
		mutate(&next)
		bytes, valid := authority.Block12Bytes(next)
		require.True(t, valid)

		return bytes - total
	}
	require.Equal(t, grant, step(func(c *authority.Block12Capacity) { c.Permits++ }))
	require.Equal(t, slot, step(func(c *authority.Block12Capacity) { c.MutationSlots++ }))
	require.Equal(t, head, step(func(c *authority.Block12Capacity) { c.TargetHeads++ }))
	require.Equal(t, healthRecord, step(func(c *authority.Block12Capacity) { c.HealthAssignments++ }))
	require.Equal(t, healthRecord, step(func(c *authority.Block12Capacity) { c.HealthStreams++ }))
	require.Equal(t, healthRecord, step(func(c *authority.Block12Capacity) { c.HealthCheckers++ }))
	require.Equal(t, healthRecord, step(func(c *authority.Block12Capacity) { c.HealthOutcomes++ }))
	require.Equal(t, healthRecord, step(func(c *authority.Block12Capacity) { c.HealthObligations++ }))

	// The named arrays explain the whole size in the same order the C layout
	// places them: grants, the mutation journal, the target heads, then health.
	// Every sealed record is a multiple of the alignment (grant 176, slot 688,
	// head 80, health record 88), so each align step adds nothing; the steps are
	// here to mirror the C code, not to model padding.
	align := func(value uint64) uint64 {
		return (value + alignment - 1) / alignment * alignment
	}
	namedTotal := func(provisioned authority.Block12Capacity) uint64 {
		journalStart := align(prefix + provisioned.Permits*grant)
		headsStart := align(journalStart + provisioned.MutationSlots*slot)
		healthStart := align(headsStart + provisioned.TargetHeads*head)

		return healthStart + healthHeader +
			(provisioned.HealthAssignments+provisioned.HealthStreams+
				provisioned.HealthCheckers+provisioned.HealthOutcomes+
				provisioned.HealthObligations)*healthRecord
	}
	require.Equal(t, total, namedTotal(capacity))

	// A second provisioned block with a different journal size and head count
	// proves the heads term and the health offset are inside the total, not
	// hidden by a favourable capacity. The journal end stays aligned by
	// construction, so this case does not claim to exercise padding.
	narrow := capacity
	narrow.MutationSlots = 1
	narrow.TargetHeads = 3
	narrowTotal, ok := authority.Block12Bytes(narrow)
	require.True(t, ok)
	require.Equal(t, narrowTotal, namedTotal(narrow))
}

// Test_Block12Layout_RefusesInvalidCapacity verifies that the layout refuses
// unprovisionable capacities instead of clamping them.
func Test_Block12Layout_RefusesInvalidCapacity(t *testing.T) {
	capacity := block12Capacity()

	refuse := func(mutate func(*authority.Block12Capacity)) {
		next := capacity
		mutate(&next)
		_, ok := authority.Block12Bytes(next)
		require.False(t, ok)
	}
	refuse(func(c *authority.Block12Capacity) { c.Permits = 0 })
	refuse(func(c *authority.Block12Capacity) { c.Permits = 16385 })
	refuse(func(c *authority.Block12Capacity) { c.MutationSlots = 0 })
	refuse(func(c *authority.Block12Capacity) { c.HealthOutcomes = 1 << 40 })

	atLimit := capacity
	atLimit.Permits = 16384
	_, ok := authority.Block12Bytes(atLimit)
	require.True(t, ok, "the cap itself is accepted")
}

// Test_Block12Layout_RefusesAppendPastJournal verifies that resolution accepts
// only an arena whose append cursor is the exact computed total: bytes appended
// behind the health arrays are refused rather than silently ignored.
func Test_Block12Layout_RefusesAppendPastJournal(t *testing.T) {
	capacity := block12Capacity()
	bytes, ok := authority.Block12Bytes(capacity)
	require.True(t, ok)

	fixture := testutils.NewBlock12Fixture(bytes, capacity)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	require.True(t, fixture.Resolves())
	require.Equal(t, capacity.HealthObligations, fixture.HealthObligations())

	fixture.ShiftAppend(8)
	require.False(t, fixture.Resolves(), "a cursor past the layout is refused")
	fixture.ShiftAppend(-16)
	require.False(t, fixture.Resolves())
	fixture.ShiftAppend(8)
	require.True(t, fixture.Resolves(), "the exact total resolves again")

	// A smaller arena than the layout is refused at initialization.
	require.Nil(t, testutils.NewBlock12Fixture(bytes-8, capacity))
}

// Test_Block12Write_ClosedAdmissionIsInert verifies the write circuit that
// exists in this candidate: while admission is closed, permit issuance,
// target-head publication and health commit change no byte at all, and opening
// admission is what makes the same calls take effect.
//
// The mutation journal is not covered here. Its record belongs to the journal
// slice, which this candidate does not contain, so neither the journal path nor
// a working backend is exercised by this test.
func Test_Block12Write_ClosedAdmissionIsInert(t *testing.T) {
	capacity := block12Capacity()
	bytes, ok := authority.Block12Bytes(capacity)
	require.True(t, ok)

	fixture := testutils.NewBlock12Fixture(bytes, capacity)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	before := fixture.Snapshot()

	// Closed admission: every working path refuses and writes nothing.
	require.False(t, fixture.IssuePermit(), "permit issuance needs admission")
	require.False(t, fixture.BindTargetHead(0, 3), "target head bind needs admission")
	require.False(t, fixture.PublishTargetHead(0, 3, 64, 65), "target head needs admission")
	require.False(t, fixture.CommitHealth(1, 0, 4, 1), "health commit needs admission")
	require.Equal(t, before, fixture.Snapshot(), "a closed circuit changes no byte")

	// Open admission: the same calls take effect on the same circuit.
	require.True(t, fixture.Admit())
	require.True(t, fixture.IssuePermit())
	require.False(t, fixture.PublishTargetHead(0, 3, 64, 65), "a pristine head is not bound")
	require.True(t, fixture.BindTargetHead(0, 3))
	bound := fixture.Snapshot()
	require.False(t, fixture.BindTargetHead(0, 4), "a bound slot is not reusable")
	require.False(t, fixture.PublishTargetHead(0, 4, 64, 65), "another owner cannot publish")
	require.Equal(t, bound, fixture.Snapshot())
	require.True(t, fixture.PublishTargetHead(0, 3, 64, 65))
	require.True(t, fixture.CommitHealth(1, 0, 4, 1))
	require.NotEqual(t, before, fixture.Snapshot())

	// Closing admission again makes the circuit inert. The transition itself
	// writes the domain state word, so the baseline is taken after it.
	require.True(t, fixture.CloseAdmission())
	closed := fixture.Snapshot()
	require.False(t, fixture.IssuePermit())
	require.False(t, fixture.PublishTargetHead(1, 4, 128, 129))
	require.False(t, fixture.CommitHealth(2, 0, 4, 2))
	require.Equal(t, closed, fixture.Snapshot())
}
