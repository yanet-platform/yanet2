package authority

import (
	"encoding/binary"
	"errors"
)

// The geometry and the emptiness rule of the two records one Service policy pair
// uses. The numbers are the ones objects/l3b/api/l3b_service_policy.h writes.

const (
	// ServicePolicyHeaderBytes is the fixed part before the frame.
	ServicePolicyHeaderBytes = 56
	// ServicePolicyMaxBytes is the frozen bound of one policy record.
	ServicePolicyMaxBytes = 832
	// PolicyCountersHeaderBytes is the fixed part before the roster rows.
	PolicyCountersHeaderBytes = 104
	// PolicyCountersRowBytes is one {worker, journal} pair.
	PolicyCountersRowBytes = 16
	// PolicyCountersMaxWorkers is the largest roster the record can name.
	PolicyCountersMaxWorkers = 45
	// PolicyCountersWordsPerWorker is the width of one future no_match row.
	PolicyCountersWordsPerWorker = 1
)

// ErrPolicyFrameNotEmpty answers a policy frame that carries rules.
var ErrPolicyFrameNotEmpty = errors.New(
	"service_policy: this pair describes only an explicit empty policy",
)

// ErrRosterUnproven answers a catalogue whose roster could not be proved.
var ErrRosterUnproven = errors.New(
	"service_policy: the dataplane roster does not prove its worker and journal pairs",
)

// ServicePolicyRecordSize is the exact length of one policy record.
func ServicePolicyRecordSize(frameBytes int) (uint64, bool) {
	if frameBytes <= 0 ||
		frameBytes > ServicePolicyMaxBytes-ServicePolicyHeaderBytes {
		return 0, false
	}

	return alignUp8(ServicePolicyHeaderBytes + uint64(frameBytes)), true
}

// PolicyCountersRecordSize is the exact length of one catalogue.
func PolicyCountersRecordSize(workers int) (uint64, bool) {
	if workers <= 0 || workers > PolicyCountersMaxWorkers {
		return 0, false
	}

	return PolicyCountersHeaderBytes + uint64(workers)*PolicyCountersRowBytes, true
}

func alignUp8(value uint64) uint64 {
	return (value + 7) / 8 * 8
}

// IsEmptyPolicyFrame reports whether the canonical policy frame is the explicit
// empty policy: the ordered source, key and revision triples and the `deny_all`
// tail, with nothing else. The record may not be used for non-empty rules.
func IsEmptyPolicyFrame(frame []byte) bool {
	remaining := frame
	for range 3 {
		if len(remaining) < 2 {
			return false
		}
		length := int(binary.BigEndian.Uint16(remaining[:2]))
		if length == 0 || length > 256 || len(remaining) < 2+length {
			return false
		}
		remaining = remaining[2+length:]
	}

	return len(remaining) == 2 && remaining[0] == 1 && remaining[1] == 0
}
