package l3b

import (
	"math/bits"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	minSessionSlots uint32 = 16
	maxSessionSlots uint32 = 1 << 30

	// DefaultInitialSessionSlots is the standard creation default.
	DefaultInitialSessionSlots uint32 = 65536
	// DefaultSessionCeiling allows one doubling from the standard initial size.
	DefaultSessionCeiling uint32 = 131072
)

// SessionCapacity is the capacity and ceiling accepted for one VS incarnation.
type SessionCapacity struct {
	Slots   uint32
	Ceiling uint32
}

// ResolveSessionCapacity resolves creation defaults before physical admission.
// A nil ceiling selects the profile; explicit zero does not.
func ResolveSessionCapacity(
	initialSlots uint32, ceiling *uint32, defaultSlots uint32, profileCeiling *uint32,
) (SessionCapacity, error) {
	if ceiling == nil {
		ceiling = profileCeiling
	}
	if ceiling == nil {
		return SessionCapacity{}, status.Error(codes.InvalidArgument, "missing session ceiling and profile default")
	}
	if err := ValidateSessionCeiling(*ceiling); err != nil {
		return SessionCapacity{}, err
	}
	if initialSlots == 0 {
		initialSlots = defaultSlots
	}
	if err := validateSessionTarget(initialSlots); err != nil {
		return SessionCapacity{}, err
	}
	return sessionCapacityWithinCeiling(roundSessionSlots(initialSlots), *ceiling)
}

// ValidateSessionCeiling checks the ceiling domain before lookup and token checks.
func ValidateSessionCeiling(ceiling uint32) error {
	if ceiling < minSessionSlots || ceiling > maxSessionSlots || ceiling&(ceiling-1) != 0 {
		return status.Error(codes.InvalidArgument, "session ceiling must be a power of two from 16 through 1073741824")
	}
	return nil
}

// ReplaceCeiling requires the current token and changes no session capacity.
func (m SessionCapacity) ReplaceCeiling(ceiling uint32, tokenCurrent bool) (SessionCapacity, error) {
	if err := ValidateSessionCeiling(ceiling); err != nil {
		return m, err
	}
	if !tokenCurrent {
		return m, status.Error(codes.Aborted, "stale virtual service token")
	}
	if err := m.validateAccepted(); err != nil {
		return m, err
	}
	next, err := sessionCapacityWithinCeiling(m.Slots, ceiling)
	if err != nil {
		return m, err
	}
	return next, nil
}

// ResizeTarget computes the next capacity without changing session state.
// The caller must check the token and the physical back under the commit guard.
func (m SessionCapacity) ResizeTarget(rawTarget uint32, tokenCurrent, hasBack bool) (SessionCapacity, error) {
	if err := validateSessionTarget(rawTarget); err != nil {
		return m, err
	}
	if !tokenCurrent {
		return m, status.Error(codes.Aborted, "stale virtual service token")
	}
	if err := m.validateAccepted(); err != nil {
		return m, err
	}
	if rawTarget < m.Slots {
		return m, status.Error(codes.FailedPrecondition, "session table cannot shrink")
	}
	if rawTarget == m.Slots {
		return m, nil
	}
	if hasBack {
		return m, status.Error(codes.FailedPrecondition, "previous session table is still retained")
	}
	next, err := sessionCapacityWithinCeiling(roundSessionSlots(rawTarget), m.Ceiling)
	if err != nil {
		return m, err
	}
	return next, nil
}

func (m SessionCapacity) validateAccepted() error {
	if ValidateSessionCeiling(m.Slots) != nil || ValidateSessionCeiling(m.Ceiling) != nil || m.Slots > m.Ceiling {
		return status.Error(codes.Unavailable, "accepted session capacity is invalid")
	}
	return nil
}

func validateSessionTarget(slots uint32) error {
	if slots == 0 || slots > maxSessionSlots {
		return status.Error(codes.InvalidArgument, "session slots must be from 1 through 1073741824")
	}
	return nil
}

func roundSessionSlots(slots uint32) uint32 {
	return max(minSessionSlots, uint32(1)<<bits.Len32(slots-1))
}

func sessionCapacityWithinCeiling(slots, ceiling uint32) (SessionCapacity, error) {
	if slots > ceiling {
		return SessionCapacity{}, status.Error(codes.FailedPrecondition, "session capacity exceeds the ceiling")
	}
	return SessionCapacity{Slots: slots, Ceiling: ceiling}, nil
}
