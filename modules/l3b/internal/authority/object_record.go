package authority

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// The immutable object records of the v2 authority.
//
// The layouts are the fixed ones of Design 3.4. These records are not the legacy
// block-base objects: a replacement keeps the stable incarnation and takes a new
// allocation identity, so every version is a separate immutable record.
//
// The bytes of the shared layout are written by C, not by this package: the
// structures below are the semantic request and the reader. Field order and width
// are the C struct's, so the words are read in host order, never in a wire order.
// The only big-endian bytes in an object are those inside the frozen export body,
// which is a protocol payload and is passed through untouched.
// AllocationRef names one immutable allocation: the location in the arena and
// the identity that is never reused. It mirrors struct l3b_allocation_ref, and
// the layer used it without declaring it, so the package did not compile.
type AllocationRef struct {
	Location uint64
	Identity uint64
}

// The create request kinds carried by the operation manifest.
//
// The producer in the control plane and the checks in this package have to agree on
// them, so they are defined here and aliased there; nothing interprets the number
// beyond equality.
const (
	PublisherV2RequestKindCreateService        uint64 = 3
	PublisherV2RequestKindCreateVirtualService uint64 = 4
	PublisherV2RequestKindCreateModuleConfig   uint64 = 5
)

const (
	// ServicePolicyBlock claims the immutable compiled policy of a service.
	ServicePolicyBlock = 1
	// ServiceBlock claims the record arena of a service.
	ServiceBlock = 2
	// VirtualServiceBlock claims the record arena of a virtual service.
	VirtualServiceBlock = 3
	// PolicyCountersBlock claims the counter catalogue of a service policy.
	PolicyCountersBlock = 10
	// VirtualServicePayloadBlock claims the arena of the export and real state.
	VirtualServicePayloadBlock = 4
	// VirtualServiceRecordBytes is the exact size of one virtual service record.
	VirtualServiceRecordBytes = 296
	// VirtualServicePayloadBytes is the fixed header of a payload record.
	VirtualServicePayloadBytes = 88
	// RealStateRowBytes is the exact size of one native real-state row.
	RealStateRowBytes = 16
	// VirtualServiceRecordFormat tags an immutable virtual service record.
	VirtualServiceRecordFormat uint32 = 0x56535201
	// VirtualServicePayloadFormat tags its frozen export and real state.
	VirtualServicePayloadFormat uint32 = 0x56535001
	// ObjectRecordSealed is the state of a complete immutable record.
	ObjectRecordSealed = 1
)

// RealStateRow is one native real of a virtual service.
//
// The administrative state is explicit: a new or re-added real is written as
// disabled, never as an absent value.
type RealStateRow struct {
	Incarnation      uint64
	ConfiguredWeight uint32
	AdminEnabled     bool
}

// VirtualServiceRecord is one immutable version of a virtual service.
type VirtualServiceRecord struct {
	Allocation         uint64
	Operation          uint64
	Predecessor        AllocationRef
	Incarnation        uint64
	Name               string
	Service            AllocationRef
	ServiceIncarnation uint64
	Payload            AllocationRef
	SessionFront       AllocationRef
	SessionBack        AllocationRef
	Health             AllocationRef
	WLC                AllocationRef
	Counters           AllocationRef
	Cleanup            AllocationRef
	ChainGeneration    uint64
	AcceptedSlots      uint32
}

// VirtualServicePayload is the frozen export of a virtual service with its native
// real state.
type VirtualServicePayload struct {
	Allocation       uint64
	Operation        uint64
	Predecessor      AllocationRef
	OwnerIncarnation uint64
	Export           []byte
	Rows             []RealStateRow
}

// objectChecksum is the FNV-1a of the exact bytes with the checksum word cleared.
func objectChecksum(bytes []byte, checksumOffset int) uint64 {
	checksum := uint64(14695981039346656037)
	for index, value := range bytes {
		if index >= checksumOffset && index < checksumOffset+8 {
			value = 0
		}
		checksum = (checksum ^ uint64(value)) * 1099511628211
	}

	return checksum
}

func getRef(source []byte, at int) AllocationRef {
	return AllocationRef{
		Location: binary.NativeEndian.Uint64(source[at : at+8]),
		Identity: binary.NativeEndian.Uint64(source[at+8 : at+16]),
	}
}

// halfZero reports whether one word of a reference is present without the other.
//
// A half-written pair proves neither a reference nor its absence, so every record
// refuses it.
func halfZero(ref AllocationRef) bool {
	return (ref.Location == 0) != (ref.Identity == 0)
}

// ParseVirtualServiceRecord reads and proves one record.
//
// The sealed state is not checked here: it is written by the arena sealer after
// this body, and a reader that resolves the record proves the state under the
// guard. Everything the bytes can prove is proved here.
func ParseVirtualServiceRecord(payload []byte) (VirtualServiceRecord, error) {
	var record VirtualServiceRecord
	if len(payload) != VirtualServiceRecordBytes {
		return record, fmt.Errorf(
			"virtual service record holds %d bytes, the fixed size is %d",
			len(payload), VirtualServiceRecordBytes,
		)
	}
	if binary.NativeEndian.Uint32(payload[8:12]) != VirtualServiceRecordFormat {
		return record, errors.New("virtual service record carries another format")
	}
	if binary.NativeEndian.Uint32(payload[12:16]) != VirtualServiceRecordBytes {
		return record, errors.New("virtual service record declares another size")
	}
	record.Allocation = binary.NativeEndian.Uint64(payload[0:8])
	record.Operation = binary.NativeEndian.Uint64(payload[16:24])
	record.Predecessor = getRef(payload, 32)
	record.Incarnation = binary.NativeEndian.Uint64(payload[56:64])
	if record.Allocation == 0 || record.Operation == 0 || record.Incarnation == 0 {
		return record, errors.New(
			"virtual service record lacks its allocation, operation or incarnation",
		)
	}
	if halfZero(record.Predecessor) {
		return record, errors.New("virtual service predecessor is half zero")
	}
	// A parsed copy is the sealed record: the state word is part of the hashed
	// image, so a building one is not this record.
	if binary.NativeEndian.Uint64(payload[24:32]) != ObjectRecordSealed {
		return record, errors.New("virtual service record is not sealed")
	}
	nameBytes := int(payload[64])
	if nameBytes == 0 || nameBytes > 79 {
		return record, errors.New(
			"virtual service name length is outside the canonical bound",
		)
	}
	for index := 65 + nameBytes; index < 144; index++ {
		if payload[index] != 0 {
			return record, errors.New("virtual service name padding is not zero")
		}
	}
	record.Name = string(payload[65 : 65+nameBytes])
	record.Service = getRef(payload, 144)
	record.ServiceIncarnation = binary.NativeEndian.Uint64(payload[160:168])
	record.Payload = getRef(payload, 168)
	record.SessionFront = getRef(payload, 184)
	record.SessionBack = getRef(payload, 200)
	record.Health = getRef(payload, 216)
	record.WLC = getRef(payload, 232)
	record.Counters = getRef(payload, 248)
	record.Cleanup = getRef(payload, 264)
	record.ChainGeneration = binary.NativeEndian.Uint64(payload[280:288])
	record.AcceptedSlots = binary.NativeEndian.Uint32(payload[288:292])
	if binary.NativeEndian.Uint32(payload[292:296]) != 0 {
		return record, errors.New("virtual service record reserved word is not zero")
	}
	if binary.NativeEndian.Uint64(payload[48:56]) != objectChecksum(payload, 48) {
		return record, errors.New("virtual service record checksum does not match")
	}

	return record, nil
}

// SuccessorVirtualService returns the replacement of a resolved record: the same
// stable incarnation, the exact predecessor and every other field copied,
// including every runtime reference.
//
// The new allocation identity and the new operation are not set here: the arena
// assigns them when the record is appended, and the append path refuses a
// nonzero allocation from the caller. The caller that resolved the previous
// version passes its location, because a reference is a pair and the record body
// does not repeat its own offset.
func SuccessorVirtualService(
	previous VirtualServiceRecord, previousLocation uint64,
) (VirtualServiceRecord, error) {
	if previousLocation == 0 {
		return VirtualServiceRecord{}, errors.New(
			"successor requires the resolved predecessor location",
		)
	}
	successor := previous
	successor.Allocation = 0
	successor.Operation = 0
	successor.Predecessor = AllocationRef{
		Location: previousLocation,
		Identity: previous.Allocation,
	}

	return successor, nil
}

// ParseVirtualServicePayload reads one payload and proves its geometry: the
// export first, the rows in authored order, the padding zero and the checksum.
func ParseVirtualServicePayload(payload []byte) (VirtualServicePayload, error) {
	var parsed VirtualServicePayload
	if len(payload) < VirtualServicePayloadBytes {
		return parsed, fmt.Errorf(
			"virtual service payload holds %d bytes, the fixed header is %d",
			len(payload), VirtualServicePayloadBytes,
		)
	}
	if binary.NativeEndian.Uint32(payload[8:12]) != VirtualServicePayloadFormat {
		return parsed, errors.New("virtual service payload carries another format")
	}
	if binary.NativeEndian.Uint32(payload[12:16]) != uint32(len(payload)) {
		return parsed, errors.New("virtual service payload declares another length")
	}
	parsed.Allocation = binary.NativeEndian.Uint64(payload[0:8])
	parsed.Operation = binary.NativeEndian.Uint64(payload[16:24])
	parsed.Predecessor = getRef(payload, 32)
	parsed.OwnerIncarnation = binary.NativeEndian.Uint64(payload[56:64])
	if parsed.Allocation == 0 || parsed.Operation == 0 ||
		parsed.OwnerIncarnation == 0 {
		return parsed, errors.New(
			"virtual service payload lacks its allocation, operation or owner",
		)
	}
	if halfZero(parsed.Predecessor) {
		return parsed, errors.New("virtual service payload predecessor is half zero")
	}
	if binary.NativeEndian.Uint64(payload[24:32]) != ObjectRecordSealed {
		return parsed, errors.New("virtual service payload is not sealed")
	}
	if binary.NativeEndian.Uint64(payload[80:88]) != 0 {
		return parsed, errors.New("virtual service payload reserved word is not zero")
	}
	exportOffset := int(binary.NativeEndian.Uint32(payload[64:68]))
	exportBytes := int(binary.NativeEndian.Uint32(payload[68:72]))
	rowOffset := int(binary.NativeEndian.Uint32(payload[72:76]))
	rowCount := int(binary.NativeEndian.Uint32(payload[76:80]))
	if (exportBytes == 0) != (exportOffset == 0) {
		return parsed, errors.New(
			"virtual service payload export offset does not match its empty tail",
		)
	}
	if (rowCount == 0) != (rowOffset == 0) {
		return parsed, errors.New(
			"virtual service payload row offset does not match its empty tail",
		)
	}
	if exportBytes != 0 {
		if exportOffset != VirtualServicePayloadBytes || exportOffset%8 != 0 ||
			exportBytes > len(payload)-exportOffset {
			return parsed, errors.New(
				"virtual service payload export is not the canonical first tail",
			)
		}
	}
	used := VirtualServicePayloadBytes + exportBytes
	if rowCount != 0 {
		aligned := (used + 7) / 8 * 8
		if rowOffset != aligned ||
			rowCount > (len(payload)-rowOffset)/RealStateRowBytes {
			return parsed, errors.New(
				"virtual service payload rows are not the canonical second tail",
			)
		}
		used = rowOffset + rowCount*RealStateRowBytes
	}
	if padded := (used + 7) / 8 * 8; padded != len(payload) {
		return parsed, errors.New(
			"virtual service payload does not end at its own length",
		)
	}
	// The alignment gap between the export and the first row is padding too.
	for index := VirtualServicePayloadBytes + exportBytes; index < rowOffset; index++ {
		if payload[index] != 0 {
			return parsed, errors.New("virtual service payload padding is not zero")
		}
	}
	for index := used; index < len(payload); index++ {
		if payload[index] != 0 {
			return parsed, errors.New("virtual service payload padding is not zero")
		}
	}
	if exportBytes > 0 {
		parsed.Export = append([]byte(nil), payload[exportOffset:exportOffset+exportBytes]...)
	}
	for index := 0; index < rowCount; index++ {
		at := rowOffset + index*RealStateRowBytes
		row := RealStateRow{
			Incarnation:      binary.NativeEndian.Uint64(payload[at : at+8]),
			ConfiguredWeight: binary.NativeEndian.Uint32(payload[at+8 : at+12]),
			AdminEnabled:     payload[at+12] != 0,
		}
		if row.Incarnation == 0 || payload[at+13] != 0 || payload[at+14] != 0 ||
			payload[at+15] != 0 {
			return parsed, errors.New("virtual service real row is not canonical")
		}
		parsed.Rows = append(parsed.Rows, row)
	}
	if binary.NativeEndian.Uint64(payload[48:56]) != objectChecksum(payload, 48) {
		return parsed, errors.New("virtual service payload checksum does not match")
	}

	return parsed, nil
}

// ApplyAdminEnabled changes the administrative state of exactly one real.
//
// It reports whether the row changed: an already equal row is not a change, and a
// missing row is an error rather than a silent append.
func ApplyAdminEnabled(
	rows []RealStateRow, incarnation uint64, enabled bool,
) (bool, error) {
	for index := range rows {
		if rows[index].Incarnation != incarnation {
			continue
		}
		if rows[index].AdminEnabled == enabled {
			return false, nil
		}
		rows[index].AdminEnabled = enabled

		return true, nil
	}

	return false, fmt.Errorf(
		"virtual service has no real with incarnation %d", incarnation,
	)
}
