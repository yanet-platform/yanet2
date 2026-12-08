package aclpb

import (
	"errors"
	"fmt"
	"reflect"

	"google.golang.org/protobuf/proto"
)

// ValidateTransports checks the rule before its transport conditions are
// compiled or converted to legacy protocol ranges.
func (m *Rule) ValidateTransports() error {
	hasIPNetwork := len(m.GetSources4()) != 0 || len(m.GetDestinations4()) != 0 ||
		len(m.GetSources6()) != 0 || len(m.GetDestinations6()) != 0
	return ValidateTransports(m.GetTransports(), len(m.GetProtoRanges()), hasIPNetwork)
}

// ValidateTransports checks a rule's transport alternatives against its legacy
// range count and the presence of IP networks on either side.
func ValidateTransports(transports []*Transport, protoRangeCount int, hasIPNetwork bool) error {
	if len(transports) == 0 {
		return nil
	}
	if protoRangeCount != 0 {
		return errors.New("transports and proto_ranges cannot both be set")
	}
	if !hasIPNetwork {
		return errors.New("transports: specify at least one IPv4 or IPv6 source or destination network")
	}
	for idx, transport := range transports {
		if err := transport.Validate(); err != nil {
			return fmt.Errorf("transports[%d]: %w", idx, err)
		}
		if transport.GetAny() != nil && len(transports) != 1 {
			return fmt.Errorf("transports[%d]: any must be the sole alternative", idx)
		}
	}
	return nil
}

// checkCondition refuses a condition whose meaning this server cannot evaluate.
func checkCondition(message proto.Message) error {
	reflected := message.ProtoReflect()
	if !reflected.IsValid() {
		return errors.New("missing condition")
	}
	if len(reflected.GetUnknown()) != 0 {
		return errors.New("unknown transport condition")
	}
	return nil
}

func conditionError(field string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}

func (m *Transport) Validate() error {
	if err := checkCondition(m); err != nil {
		return err
	}
	protocol := m.GetProtocol()
	// A Go caller can assign a nil wrapper to the oneof interface.
	if protocol != nil && reflect.ValueOf(protocol).IsNil() {
		protocol = nil
	}
	switch p := protocol.(type) {
	case *Transport_Tcp:
		return conditionError("tcp", checkCondition(p.Tcp))
	case *Transport_Udp:
		return conditionError("udp", checkCondition(p.Udp))
	case *Transport_Icmp:
		return conditionError("icmp", p.Icmp.Validate())
	case *Transport_Icmpv6:
		return conditionError("icmpv6", p.Icmpv6.Validate())
	case *Transport_IpProtocol:
		if p.IpProtocol > 255 {
			return errors.New("ip_protocol must be in 0..255")
		}
		return nil
	case *Transport_Any:
		return conditionError("any", checkCondition(p.Any))
	default:
		return errors.New("protocol is required")
	}
}

func (m *Icmp) Validate() error {
	if err := checkCondition(m); err != nil {
		return err
	}
	types := m.GetTypes()
	if types == nil {
		return nil
	}
	if err := checkCondition(types); err != nil {
		return fmt.Errorf("types: %w", err)
	}
	if len(types.GetValues()) == 0 {
		return errors.New("types.values must contain at least one ICMP type")
	}
	for idx, value := range types.GetValues() {
		if value > 255 {
			return fmt.Errorf("types.values[%d] must be in 0..255", idx)
		}
	}
	return nil
}

// Flags returns the required flag values and the bits that participate in the match.
func (m *Tcp) Flags() (value, mask uint8) {
	for bit, field := range [...]*bool{m.Fin, m.Syn, m.Rst, m.Psh, m.Ack, m.Urg, m.Ece, m.Cwr} {
		if field == nil {
			continue
		}
		mask |= 1 << bit
		if *field {
			value |= 1 << bit
		}
	}
	return value, mask
}
