package testutils

/*
#cgo CFLAGS: -I../../../../
#include "modules/l3b/dataplane/l3b_enrollment.h"

static bool l3b_test_enrollment_drain(void) {
	struct l3b_domain_gate gate = {.state = 7};
	struct l3b_enrollment_slot slots[2] = {0};
	uint64_t epoch = l3b_gate_open_epoch(&gate);
	if (!l3b_enrollment_try_enter(&gate, &slots[1], epoch) ||
	    l3b_enrollment_try_enter(&gate, &slots[1], epoch) ||
	    l3b_gate_close(&gate, epoch - 1) ||
	    !l3b_gate_close(&gate, epoch) ||
	    l3b_gate_drained(&gate, epoch, slots, 2)) {
		return false;
	}
	l3b_enrollment_leave(&slots[1]);
	return l3b_gate_drained(&gate, epoch, slots, 2);
}

static bool l3b_test_enrollment_late_entry(void) {
	struct l3b_domain_gate gate = {.state = 7};
	struct l3b_enrollment_slot slot = {0};
	uint64_t epoch = l3b_gate_open_epoch(&gate);
	return l3b_gate_close(&gate, epoch) &&
	       l3b_gate_drained(&gate, epoch, &slot, 1) &&
	       !l3b_enrollment_try_enter(&gate, &slot, epoch) &&
	       l3b_gate_open_epoch(&gate) == 0 &&
	       l3b_gate_drained(&gate, epoch, &slot, 1);
}
*/
import "C"

// EnrollmentDrain checks closure while an admitted participant still holds its slot.
func EnrollmentDrain() bool {
	return bool(C.l3b_test_enrollment_drain())
}

// EnrollmentLateEntry checks a delayed entrant after the closed roster was scanned.
func EnrollmentLateEntry() bool {
	return bool(C.l3b_test_enrollment_late_entry())
}
