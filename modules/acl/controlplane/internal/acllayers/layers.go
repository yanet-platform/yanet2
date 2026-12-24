package acllayers

import (
	"errors"
	"fmt"
)

// Kind identifies the layer a rule belongs to.
type Kind int32

const (
	KindUnspecified Kind = iota
	KindL2
	KindL3
	KindL4
)

// ValidateLayers keeps network, IP and transport conditions in separate layers.
func (m Kind) ValidateLayers(networks, ip, transport bool) error {
	switch m {
	case KindL2:
		if networks {
			return errors.New("an l2 rule carries no network condition")
		}
	case KindL3, KindL4:
	case KindUnspecified:
		return errors.New("rule kind is required")
	default:
		return fmt.Errorf("unknown rule kind %d", m)
	}
	if ip && m != KindL3 {
		return errors.New("protocol ranges and fragment conditions require an l3 rule")
	}
	if transport && m != KindL4 {
		return errors.New("transport and port conditions require an l4 rule")
	}
	return nil
}
