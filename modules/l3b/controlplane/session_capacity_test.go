package l3b_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	controlplane "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
)

// Test_SessionCapacity_Resolve verifies that creation rounds the physical size,
// not the ceiling, and distinguishes absence from an explicit zero ceiling.
func Test_SessionCapacity_Resolve(t *testing.T) {
	standard := controlplane.DefaultSessionCeiling
	minimum, medium, maximum := uint32(16), uint32(1024), uint32(1<<30)
	zero, nonPower := uint32(0), uint32(1000)
	cases := []struct {
		name    string
		initial uint32
		ceiling *uint32
		profile *uint32
		want    controlplane.SessionCapacity
		code    codes.Code
	}{
		{"omitted size and ceiling use profile", 0, nil, &standard, controlplane.SessionCapacity{Slots: 65536, Ceiling: 131072}, codes.OK},
		{"explicit ceiling overrides profile", 1, &minimum, &standard, controlplane.SessionCapacity{Slots: 16, Ceiling: 16}, codes.OK},
		{"explicit size rounds up", 1000, &medium, nil, controlplane.SessionCapacity{Slots: 1024, Ceiling: 1024}, codes.OK},
		{"maximum size fits", maximum, &maximum, nil, controlplane.SessionCapacity{Slots: maximum, Ceiling: maximum}, codes.OK},
		{"missing ceiling and profile reject", 16, nil, nil, controlplane.SessionCapacity{}, codes.InvalidArgument},
		{"explicit zero ceiling rejects despite profile", 16, &zero, &standard, controlplane.SessionCapacity{}, codes.InvalidArgument},
		{"ceiling is never rounded", 16, &nonPower, nil, controlplane.SessionCapacity{}, codes.InvalidArgument},
		{"initial slot domain rejects before rounding", maximum + 1, &maximum, nil, controlplane.SessionCapacity{}, codes.InvalidArgument},
		{"rounded capacity cannot exceed ceiling", 1025, &medium, nil, controlplane.SessionCapacity{}, codes.FailedPrecondition},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := controlplane.ResolveSessionCapacity(tc.initial, tc.ceiling, controlplane.DefaultInitialSessionSlots, tc.profile)
			if tc.code == codes.OK {
				require.NoError(t, err)
			} else {
				require.Equal(t, tc.code, status.Code(err), "%v", err)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_SessionCapacity_Resize verifies that the raw target is compared before
// rounding, and readers retaining a back only block actual growth.
func Test_SessionCapacity_Resize(t *testing.T) {
	current := controlplane.SessionCapacity{Slots: 1024, Ceiling: 2048}
	cases := []struct {
		name         string
		target       uint32
		tokenCurrent bool
		hasBack      bool
		wantSlots    uint32
		code         codes.Code
	}{
		{"omitted or zero target rejects before token check", 0, false, false, 1024, codes.InvalidArgument},
		{"stale token rejects even equal target", 1024, false, false, 1024, codes.Aborted},
		{"raw shrink rejects even when it rounds to same size", 1000, true, false, 1024, codes.FailedPrecondition},
		{"equal is a no-op while back drains", 1024, true, true, 1024, codes.OK},
		{"back blocks growth", 1025, true, true, 1024, codes.FailedPrecondition},
		{"larger target rounds to at least twice the size", 1025, true, false, 2048, codes.OK},
		{"growth above ceiling is not clamped", 2049, true, false, 1024, codes.FailedPrecondition},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := current.ResizeTarget(tc.target, tc.tokenCurrent, tc.hasBack)
			if tc.code == codes.OK {
				require.NoError(t, err)
			} else {
				require.Equal(t, tc.code, status.Code(err), "%v", err)
			}
			require.Equal(t, controlplane.SessionCapacity{Slots: tc.wantSlots, Ceiling: current.Ceiling}, got)
		})
	}
}

// Test_SessionCapacity_ReplaceCeiling verifies that a valid but insufficient
// ceiling cannot mask a stale token or resize an accepted table.
func Test_SessionCapacity_ReplaceCeiling(t *testing.T) {
	current := controlplane.SessionCapacity{Slots: 1024, Ceiling: 2048}
	cases := []struct {
		name         string
		ceiling      uint32
		tokenCurrent bool
		wantCeiling  uint32
		code         codes.Code
	}{
		{"invalid domain before stale token", 1023, false, 2048, codes.InvalidArgument},
		{"stale token before insufficient ceiling", 512, false, 2048, codes.Aborted},
		{"current token with insufficient ceiling", 512, true, 2048, codes.FailedPrecondition},
		{"same capacity under lowered ceiling", 1024, true, 1024, codes.OK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := current.ReplaceCeiling(tc.ceiling, tc.tokenCurrent)
			if tc.code == codes.OK {
				require.NoError(t, err)
			} else {
				require.Equal(t, tc.code, status.Code(err), "%v", err)
			}
			require.Equal(t, controlplane.SessionCapacity{Slots: current.Slots, Ceiling: tc.wantCeiling}, got)
		})
	}
}

// Test_SessionCapacity_InvalidAcceptedState verifies that an invalid accepted
// pair cannot yield a successful replacement or equal-target no-op.
func Test_SessionCapacity_InvalidAcceptedState(t *testing.T) {
	empty := controlplane.SessionCapacity{}
	next, err := empty.ReplaceCeiling(16, true)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, empty, next)

	inconsistent := controlplane.SessionCapacity{Slots: 32, Ceiling: 16}
	next, err = inconsistent.ResizeTarget(32, true, false)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, inconsistent, next)
}
