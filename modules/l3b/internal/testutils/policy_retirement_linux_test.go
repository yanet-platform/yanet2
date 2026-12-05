package testutils_test

import (
	testutils "github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

import "testing"

func TestPolicyPinRetirement(t *testing.T) {
	if n := testutils.PolicyRetirementFailure(); n != 0 {
		t.Fatalf("policy retirement checkpoint %d", n)
	}
}
