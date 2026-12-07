package authority

/*
#include <stdint.h>
#include <string.h>

#include "modules/l3b/dataplane/l3b_object_records.h"

// The shared layout is written here, in C, and nowhere else.
//
// Go passes the semantic request; C fills the native words, the zero reserved
// fields and the checksum while the record is still BUILDING, and only then
// publishes the sealed state. Go never copies its own byte image into this
// memory, so the bytes have exactly one author.
static int go_vs_record_write(
	uint8_t *buffer, uint64_t bytes,
	uint64_t allocation, uint64_t operation,
	uint64_t predecessor_location, uint64_t predecessor_identity,
	uint64_t incarnation,
	const uint8_t *name, uint64_t name_bytes,
	uint64_t service_location, uint64_t service_identity,
	uint64_t service_incarnation,
	uint64_t payload_location, uint64_t payload_identity,
	uint64_t front_location, uint64_t front_identity,
	uint64_t back_location, uint64_t back_identity,
	uint64_t health_location, uint64_t health_identity,
	uint64_t wlc_location, uint64_t wlc_identity,
	uint64_t counters_location, uint64_t counters_identity,
	uint64_t cleanup_location, uint64_t cleanup_identity,
	uint64_t chain_generation, uint32_t accepted_slots
) {
	if (buffer == NULL || bytes != sizeof(struct l3b_vs_record_v1) ||
	    name == NULL) {
		return 0;
	}
	struct l3b_vs_record_v1 *record = (struct l3b_vs_record_v1 *)buffer;
	struct l3b_vs_record_fields fields;
	memset(&fields, 0, sizeof(fields));
	fields.allocation = allocation;
	fields.operation = operation;
	fields.predecessor.location = predecessor_location;
	fields.predecessor.identity = predecessor_identity;
	fields.incarnation = incarnation;
	fields.name = (const char *)name;
	fields.name_bytes = name_bytes;
	fields.service.location = service_location;
	fields.service.identity = service_identity;
	fields.service_incarnation = service_incarnation;
	fields.payload.location = payload_location;
	fields.payload.identity = payload_identity;
	fields.session_front.location = front_location;
	fields.session_front.identity = front_identity;
	fields.session_back.location = back_location;
	fields.session_back.identity = back_identity;
	fields.health.location = health_location;
	fields.health.identity = health_identity;
	fields.wlc.location = wlc_location;
	fields.wlc.identity = wlc_identity;
	fields.counters.location = counters_location;
	fields.counters.identity = counters_identity;
	fields.cleanup.location = cleanup_location;
	fields.cleanup.identity = cleanup_identity;
	fields.chain_generation = chain_generation;
	fields.accepted_slots = accepted_slots;

	return l3b_vs_record_write(record, &fields) ? 1 : 0;
}

static int go_vs_payload_write(
	uint8_t *buffer, uint64_t bytes,
	uint64_t allocation, uint64_t operation,
	uint64_t predecessor_location, uint64_t predecessor_identity,
	uint64_t owner_incarnation,
	const uint8_t *export_bytes, uint64_t export_length,
	const struct l3b_vs_real_state_row *rows, uint64_t row_count
) {
	if (buffer == NULL) {
		return 0;
	}
	struct l3b_vs_payload_v1 *record = (struct l3b_vs_payload_v1 *)buffer;
	struct l3b_vs_payload_fields fields;
	memset(&fields, 0, sizeof(fields));
	fields.allocation = allocation;
	fields.operation = operation;
	fields.predecessor.location = predecessor_location;
	fields.predecessor.identity = predecessor_identity;
	fields.owner_incarnation = owner_incarnation;
	fields.export_bytes = export_bytes;
	fields.export_length = export_length;
	fields.rows = rows;
	fields.row_count = row_count;

	return l3b_vs_payload_write(record, bytes, &fields) ? 1 : 0;
}
*/
import "C"

import (
	"errors"
	"unsafe"
)

// WriteVirtualServiceRecord asks C to write one record into the given memory.
//
// The buffer is the caller's: the arena cell in the product and a plain slice in a
// check. This function does not encode anything on the Go side, so the shared
// bytes have a single author.
func WriteVirtualServiceRecord(
	buffer []byte, record VirtualServiceRecord,
) error {
	if len(buffer) != VirtualServiceRecordBytes {
		return errors.New(
			"virtual service record buffer does not match the fixed size",
		)
	}
	if record.Name == "" {
		return errors.New("virtual service record requires a name")
	}
	name := []byte(record.Name)
	if len(name) > 79 {
		return errors.New("virtual service record name exceeds the canonical bound")
	}
	written := C.go_vs_record_write(
		(*C.uint8_t)(unsafe.Pointer(&buffer[0])),
		C.uint64_t(len(buffer)),
		C.uint64_t(record.Allocation), C.uint64_t(record.Operation),
		C.uint64_t(record.Predecessor.Location), C.uint64_t(record.Predecessor.Identity),
		C.uint64_t(record.Incarnation),
		(*C.uint8_t)(unsafe.Pointer(&name[0])), C.uint64_t(len(name)),
		C.uint64_t(record.Service.Location), C.uint64_t(record.Service.Identity),
		C.uint64_t(record.ServiceIncarnation),
		C.uint64_t(record.Payload.Location), C.uint64_t(record.Payload.Identity),
		C.uint64_t(record.SessionFront.Location), C.uint64_t(record.SessionFront.Identity),
		C.uint64_t(record.SessionBack.Location), C.uint64_t(record.SessionBack.Identity),
		C.uint64_t(record.Health.Location), C.uint64_t(record.Health.Identity),
		C.uint64_t(record.WLC.Location), C.uint64_t(record.WLC.Identity),
		C.uint64_t(record.Counters.Location), C.uint64_t(record.Counters.Identity),
		C.uint64_t(record.Cleanup.Location), C.uint64_t(record.Cleanup.Identity),
		C.uint64_t(record.ChainGeneration), C.uint32_t(record.AcceptedSlots),
	)
	if written == 0 {
		return ErrJournalRefused
	}

	return nil
}

// WriteVirtualServicePayload asks C to write one payload into the given memory.
//
// The tail geometry is computed by C from the same constants the reader checks, so
// the writer and the reader cannot disagree about where a tail starts.
func WriteVirtualServicePayload(
	buffer []byte, payload VirtualServicePayload,
) error {
	if len(buffer) < VirtualServicePayloadBytes {
		return errors.New(
			"virtual service payload buffer is shorter than the fixed header",
		)
	}
	rows := make([]C.struct_l3b_vs_real_state_row, len(payload.Rows))
	for index, row := range payload.Rows {
		rows[index].incarnation = C.uint64_t(row.Incarnation)
		rows[index].configured_weight = C.uint32_t(row.ConfiguredWeight)
		if row.AdminEnabled {
			rows[index].admin_enabled = 1
		}
	}
	var export *C.uint8_t
	if len(payload.Export) > 0 {
		export = (*C.uint8_t)(unsafe.Pointer(&payload.Export[0]))
	}
	var rowPointer *C.struct_l3b_vs_real_state_row
	if len(rows) > 0 {
		rowPointer = &rows[0]
	}
	written := C.go_vs_payload_write(
		(*C.uint8_t)(unsafe.Pointer(&buffer[0])),
		C.uint64_t(len(buffer)),
		C.uint64_t(payload.Allocation), C.uint64_t(payload.Operation),
		C.uint64_t(payload.Predecessor.Location), C.uint64_t(payload.Predecessor.Identity),
		C.uint64_t(payload.OwnerIncarnation),
		export, C.uint64_t(len(payload.Export)),
		rowPointer, C.uint64_t(len(rows)),
	)
	if written == 0 {
		return ErrJournalRefused
	}

	return nil
}
