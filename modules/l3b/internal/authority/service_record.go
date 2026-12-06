package authority

import (
	"encoding/binary"
	"errors"
)

// ServiceRecordBytes is the fixed part of one sealed service record; the F30
// service export follows it as the record's only tail.
const ServiceRecordBytes = 184

// ServiceRecordFormat is the sealed format word of a service record.
const ServiceRecordFormat uint32 = 0x53564301

// ServiceRecord is one immutable version of a service.
//
// The policy references are a whole pair: both are absent or both are present.
// The export is the version-1 body of the service read, kept byte for byte.
type ServiceRecord struct {
	Allocation     uint64
	Operation      uint64
	Predecessor    AllocationRef
	Incarnation    uint64
	Name           string
	CompiledPolicy AllocationRef
	PolicyCounters AllocationRef
	Export         []byte
}

// ServiceRecordSize returns the exact length of a service record with this export.
//
// The export is never empty: a service that cannot be read back is not an
// accepted service, so its record always carries one.
func ServiceRecordSize(exportBytes uint64) (uint64, bool) {
	if exportBytes == 0 || exportBytes > uint64(^uint32(0))-ServiceRecordBytes {
		return 0, false
	}
	total := (ServiceRecordBytes + exportBytes + 7) &^ 7
	if total > uint64(^uint32(0)) {
		return 0, false
	}

	return total, true
}

// ParseServiceRecord reads one sealed service record.
func ParseServiceRecord(payload []byte) (ServiceRecord, error) {
	var record ServiceRecord
	if len(payload) <= ServiceRecordBytes ||
		len(payload)%8 != 0 ||
		binary.NativeEndian.Uint32(payload[8:12]) != ServiceRecordFormat {
		return record, errors.New("service record prefix is not a sealed service")
	}
	if binary.NativeEndian.Uint32(payload[12:16]) != uint32(len(payload)) {
		return record, errors.New("service record length does not match its body")
	}
	record.Allocation = binary.NativeEndian.Uint64(payload[0:8])
	record.Operation = binary.NativeEndian.Uint64(payload[16:24])
	record.Predecessor = getRef(payload, 32)
	record.Incarnation = binary.NativeEndian.Uint64(payload[56:64])
	length := int(payload[64])
	if length == 0 || length > 79 {
		return record, errors.New("service record name is not canonical")
	}
	record.Name = string(payload[65 : 65+length])
	record.CompiledPolicy = getRef(payload, 144)
	record.PolicyCounters = getRef(payload, 160)
	exportOffset := binary.NativeEndian.Uint32(payload[176:180])
	exportBytes := binary.NativeEndian.Uint32(payload[180:184])
	if exportOffset != ServiceRecordBytes || exportBytes == 0 ||
		uint64(exportOffset)+uint64(exportBytes) > uint64(len(payload)) {
		return record, errors.New("service record export is not the canonical tail")
	}
	used := uint64(exportOffset) + uint64(exportBytes)
	for index := used; index < uint64(len(payload)); index++ {
		if payload[index] != 0 {
			return record, errors.New("service record padding is not zero")
		}
	}
	record.Export = append([]byte(nil), payload[exportOffset:used]...)

	return record, nil
}
