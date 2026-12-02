package authority_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

func virtualServiceRecordFixture() authority.VirtualServiceRecord {
	return authority.VirtualServiceRecord{
		Allocation:         0x5001,
		Operation:          100,
		Predecessor:        authority.AllocationRef{Location: 0x2000, Identity: 0x4001},
		Incarnation:        0x3001,
		Name:               "vs1",
		Service:            authority.AllocationRef{Location: 0x1000, Identity: 0x2001},
		ServiceIncarnation: 0x2001,
		Payload:            authority.AllocationRef{Location: 0x6000, Identity: 0x6001},
		SessionFront:       authority.AllocationRef{Location: 0x6100, Identity: 0x6101},
		SessionBack:        authority.AllocationRef{Location: 0x6200, Identity: 0x6201},
		Health:             authority.AllocationRef{Location: 0x6300, Identity: 0x6301},
		WLC:                authority.AllocationRef{Location: 0x6400, Identity: 0x6401},
		Counters:           authority.AllocationRef{Location: 0x6500, Identity: 0x6501},
		Cleanup:            authority.AllocationRef{Location: 0x6600, Identity: 0x6601},
		ChainGeneration:    7,
		AcceptedSlots:      3,
	}
}

// Test_VirtualServiceRecord_IsWrittenByCAndReadByGo verifies that the shared
// layout has one author: C writes the native bytes and the Go reader reproduces
// exactly the semantic record, field by field.
func Test_VirtualServiceRecord_IsWrittenByCAndReadByGo(t *testing.T) {
	record := virtualServiceRecordFixture()
	buffer := make([]byte, authority.VirtualServiceRecordBytes)
	require.NoError(t, authority.WriteVirtualServiceRecord(buffer, record))
	require.Len(t, buffer, authority.VirtualServiceRecordBytes)

	parsed, err := authority.ParseVirtualServiceRecord(buffer)
	require.NoError(t, err)
	require.Equal(t, record, parsed)

	// The record carries no tail: another length is not this record.
	_, err = authority.ParseVirtualServiceRecord(buffer[:len(buffer)-1])
	require.Error(t, err)

	// A sealed record is sealed once: the C writer refuses to build over it.
	require.ErrorIs(t,
		authority.WriteVirtualServiceRecord(buffer, record),
		authority.ErrJournalRefused)

	// A changed body is not the sealed record.
	tampered := append([]byte(nil), buffer...)
	tampered[144] ^= 0xff
	_, err = authority.ParseVirtualServiceRecord(tampered)
	require.Error(t, err)
}

// Test_VirtualServiceRecord_RefusesAHalfPredecessor verifies the reference rule:
// a predecessor is absent on create or exact on replacement, never half written.
func Test_VirtualServiceRecord_RefusesAHalfPredecessor(t *testing.T) {
	record := virtualServiceRecordFixture()
	record.Predecessor = authority.AllocationRef{Location: 0x2000}
	require.ErrorIs(t,
		authority.WriteVirtualServiceRecord(make([]byte, authority.VirtualServiceRecordBytes), record),
		authority.ErrJournalRefused)

	record.Predecessor = authority.AllocationRef{Identity: 0x4001}
	require.ErrorIs(t,
		authority.WriteVirtualServiceRecord(make([]byte, authority.VirtualServiceRecordBytes), record),
		authority.ErrJournalRefused)
}

// Test_SuccessorVirtualService_KeepsTheObject verifies the minimal replacement:
// the same stable incarnation and every runtime reference, a new allocation
// identity and operation, and the exact predecessor.
func Test_SuccessorVirtualService_KeepsTheObject(t *testing.T) {
	previous := virtualServiceRecordFixture()
	successor, err := authority.SuccessorVirtualService(previous, 0x2000)
	require.NoError(t, err)
	require.Equal(t, previous.Incarnation, successor.Incarnation)
	require.Equal(t, previous.Service, successor.Service)
	require.Equal(t, previous.Payload, successor.Payload)
	require.Equal(t, previous.SessionFront, successor.SessionFront)
	require.Equal(t, previous.SessionBack, successor.SessionBack)
	require.Equal(t, previous.Health, successor.Health)
	require.Equal(t, previous.WLC, successor.WLC)
	require.Equal(t, previous.Counters, successor.Counters)
	require.Equal(t, previous.Cleanup, successor.Cleanup)
	require.Equal(t, previous.ChainGeneration, successor.ChainGeneration)
	require.Equal(t, previous.AcceptedSlots, successor.AcceptedSlots)
	// The new identity and operation belong to the arena, so the successor
	// carries none: the append assigns both.
	require.Zero(t, successor.Allocation)
	require.Zero(t, successor.Operation)
	require.Equal(t, authority.AllocationRef{Location: 0x2000, Identity: 0x5001},
		successor.Predecessor)

	_, err = authority.SuccessorVirtualService(previous, 0)
	require.Error(t, err)
}

func virtualServicePayloadFixture() authority.VirtualServicePayload {
	return authority.VirtualServicePayload{
		Allocation:       0x6002,
		Operation:        101,
		Predecessor:      authority.AllocationRef{Location: 0x6000, Identity: 0x6001},
		OwnerIncarnation: 0x3001,
		Export:           []byte{0x0a, 0x03, 'v', 's', '1'},
		Rows: []authority.RealStateRow{
			{Incarnation: 0x7001, ConfiguredWeight: 1},
			{Incarnation: 0x7002, ConfiguredWeight: 3, AdminEnabled: true},
		},
	}
}

// Test_VirtualServicePayload_IsTheCanonicalTail verifies the geometry C writes
// and Go checks: the export first, the rows at an aligned offset, zero padding,
// and the row's administrative byte at offset 12.
func Test_VirtualServicePayload_IsTheCanonicalTail(t *testing.T) {
	payload := virtualServicePayloadFixture()
	// 88-byte header, 5-byte export padded to 96, two 16-byte rows, no final pad.
	buffer := make([]byte, 128)
	require.NoError(t, authority.WriteVirtualServicePayload(buffer, payload))
	require.Equal(t, byte(0), buffer[96+12])
	require.Equal(t, byte(1), buffer[112+12])

	parsed, err := authority.ParseVirtualServicePayload(buffer)
	require.NoError(t, err)
	require.Equal(t, payload.Export, parsed.Export)
	require.Equal(t, payload.Rows, parsed.Rows)

	// Padding is zero and is part of the record.
	corruptedPadding := append([]byte(nil), buffer...)
	corruptedPadding[93] = 1
	_, err = authority.ParseVirtualServicePayload(corruptedPadding)
	require.Error(t, err)

	// A row reserved byte is zero by format.
	corruptedRow := append([]byte(nil), buffer...)
	corruptedRow[96+13] = 1
	_, err = authority.ParseVirtualServicePayload(corruptedRow)
	require.Error(t, err)

	// The checksum covers the rows, so changing one is not a silent edit.
	corruptedWeight := append([]byte(nil), buffer...)
	corruptedWeight[96+9] ^= 0xff
	_, err = authority.ParseVirtualServicePayload(corruptedWeight)
	require.Error(t, err)

	// A buffer that does not match the geometry C computes is refused.
	require.ErrorIs(t,
		authority.WriteVirtualServicePayload(make([]byte, 127), payload),
		authority.ErrJournalRefused)
}

// Test_ApplyAdminEnabled_ChangesOnlyTheState verifies the minimal mutation: one
// real flips one byte, and the rewritten record differs in that byte and the
// checksum only.
func Test_ApplyAdminEnabled_ChangesOnlyTheState(t *testing.T) {
	payload := virtualServicePayloadFixture()
	before := make([]byte, 128)
	require.NoError(t, authority.WriteVirtualServicePayload(before, payload))

	changed, err := authority.ApplyAdminEnabled(payload.Rows, 0x7001, true)
	require.NoError(t, err)
	require.True(t, changed)
	after := make([]byte, 128)
	require.NoError(t, authority.WriteVirtualServicePayload(after, payload))

	for index := range before {
		if before[index] == after[index] {
			continue
		}
		inRow := index >= 96 && index < 128
		inChecksum := index >= 48 && index < 56
		require.True(t, inRow || inChecksum,
			"byte %d changed outside the real state and the checksum", index)
	}
	require.NotEqual(t, before[96:128], after[96:128])
	require.Equal(t, byte(1), after[96+12])

	// The same value again is not a change.
	changed, err = authority.ApplyAdminEnabled(payload.Rows, 0x7001, true)
	require.NoError(t, err)
	require.False(t, changed)

	// A real that is not in the payload is an error, not an append.
	_, err = authority.ApplyAdminEnabled(payload.Rows, 0x7003, true)
	require.Error(t, err)
}
