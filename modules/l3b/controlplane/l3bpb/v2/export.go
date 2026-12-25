package l3bpb

// VS snapshots use version 1. Module and Service snapshots use version 2.
//
// A body is canonical: fields ascend by number, a scalar without presence that
// equals its proto3 default is absent, a map-like collection is ordered by its
// key, and a collection whose order is semantic keeps the order it was given. A
// field with explicit presence is written whenever it is set, even to the
// default value: admin_enabled = false is a fact, and the reader keeps that field
// as Option<bool> for the same reason. Nested messages are marshalled by the
// protobuf runtime, which gives that field order and default handling; the
// envelopes, which no proto declares, are written here with the wire primitives.
//
// What is refused is only what the encoder needs to write a body at all: a
// missing descriptor, module configuration, observation state or real key, a
// service export without a name, and one diagnostic identity twice.
// Everything else belongs to the accepting side: descriptor members, bindings
// and the descriptor's own name are checked by their validators, and the
// encoder does not restate those rules.
//
// The caller therefore passes the accepted state, which the accepting side has
// already validated, including its refusal of unknown fields.

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// AcceptedRealState is one read-only real observation of a virtual service
// export.
type AcceptedRealState struct {
	// Real is the identity the observation belongs to.
	Real *RealRef
	// ConfiguredWeight is the weight the accepted configuration holds.
	ConfiguredWeight uint32
	// AdminEnabled is the administrative state the accepted configuration
	// recorded. A nil value means it recorded none, and the field is then absent:
	// "not recorded" and "disabled" are different facts and must not share an
	// encoding.
	AdminEnabled *bool
}

// NormalizeMetadata treats empty metadata as omitted on the service and its reals.
func (m *VirtualService) NormalizeMetadata() {
	if m.GetMetadata() == "" {
		m.Metadata = nil
	}
	for _, real := range m.GetReals().GetMembers() {
		if real != nil && real.GetMetadata() == "" {
			real.Metadata = nil
		}
	}
}

// EncodeVirtualServiceExport returns the version 1 body for one accepted
// virtual service.
//
// real_state is diagnostics, and the format orders it: two elements of one
// identity are refused, because the same identity twice can carry different
// weights and choosing one would publish a snapshot the accepted state does not
// describe. The descriptor itself is published as it was accepted, member order
// included: the write path sends that list back in order, so re-ordering it here
// would change the accepted document rather than normalise it.
func EncodeVirtualServiceExport(vs *VirtualService, actualSlots uint32, reals []AcceptedRealState) ([]byte, error) {
	if vs == nil {
		return nil, errors.New("the virtual service export carries no descriptor")
	}
	if vs.Metadata != nil && vs.GetMetadata() == "" || slices.ContainsFunc(vs.GetReals().GetMembers(), func(real *Real) bool {
		return real != nil && real.Metadata != nil && real.GetMetadata() == ""
	}) {
		vs = proto.CloneOf(vs)
		vs.NormalizeMetadata()
	}
	rawDescriptor, err := proto.Marshal(vs)
	if err != nil {
		return nil, fmt.Errorf("marshal the virtual service descriptor: %w", err)
	}

	states := make([]encodedReal, 0, len(reals))
	for idx, real := range reals {
		raw, ref, err := encodeAcceptedReal(real)
		if err != nil {
			return nil, fmt.Errorf("real_state[%d]: %w", idx, err)
		}
		states = append(states, encodedReal{Ref: ref, Body: raw})
	}
	sort.SliceStable(states, func(i, j int) bool {
		return compareRealRefs(states[i].Ref, states[j].Ref) < 0
	})
	for idx := 1; idx < len(states); idx++ {
		if compareRealRefs(states[idx-1].Ref, states[idx].Ref) == 0 {
			return nil, fmt.Errorf("real_state carries %s twice", realRefText(states[idx].Ref))
		}
	}

	body := appendBytes(nil, 1, rawDescriptor)
	if actualSlots != 0 {
		body = appendVarint(body, 2, uint64(actualSlots))
	}
	for _, state := range states {
		body = appendBytes(body, 3, state.Body)
	}
	return body, nil
}

// EncodeModuleConfigExport returns the version 2 body for one accepted module
// configuration.
//
// The binding list keeps the order it was accepted in: order affects accepted
// equality (F23), and a duplicate member is rejected by the owning API rather
// than reordered or dropped here.
func EncodeModuleConfigExport(config *ModuleConfig) ([]byte, error) {
	if config == nil {
		return nil, errors.New("the module config export carries no configuration")
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if config.Metadata != nil && config.GetMetadata() == "" {
		config = proto.CloneOf(config)
		config.Metadata = nil
	}
	raw, err := proto.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("marshal the module configuration: %w", err)
	}
	return appendBytes(nil, 1, raw), nil
}

// EncodeServiceExport returns the canonical v2 service and policy snapshot.
func EncodeServiceExport(s *ServiceState) ([]byte, error) {
	if err := validateUnknown("service", s); err != nil {
		return nil, err
	}
	if err := validateName("name", s.GetName()); err != nil {
		return nil, err
	}
	if err := s.GetPolicyRef().Validate(); err != nil {
		return nil, err
	}
	if s.Policy != nil {
		if err := s.Policy.Validate(); err != nil {
			return nil, err
		}
		if !proto.Equal(s.PolicyRef, s.Policy.PolicyRef) {
			return nil, errors.New("policy reference mismatch")
		}
		if err := validateIdentity("policy_token", s.PolicyToken); err != nil {
			return nil, err
		}
	} else if len(s.PolicyToken) != 0 {
		return nil, errors.New("unexpected policy token")
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(s)
}

// encodedReal is one accepted real with the identity it is ordered by.
type encodedReal struct {
	Ref  *RealRef
	Body []byte
}

// encodeAcceptedReal writes one AcceptedReal.
func encodeAcceptedReal(real AcceptedRealState) ([]byte, *RealRef, error) {
	if real.Real == nil {
		return nil, nil, errors.New("the state carries no real identity")
	}
	if real.Real.GetKey() == nil {
		return nil, nil, errors.New("the state carries no real key")
	}
	raw, err := proto.Marshal(real.Real)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal the real identity: %w", err)
	}
	body := appendBytes(nil, 1, raw)
	if real.ConfiguredWeight != 0 {
		body = appendVarint(body, 2, uint64(real.ConfiguredWeight))
	}
	if real.AdminEnabled != nil {
		value := uint64(0)
		if *real.AdminEnabled {
			value = 1
		}
		body = appendVarint(body, 3, value)
	}
	return body, real.Real, nil
}

// compareRealKeys orders one real key the way the format requires: the
// destination address by length and then bytes, the port with absence before a
// value and then by value.
func compareRealKeys(left, right *RealKey) int {
	if cmp := compareBytes(left.GetDestinationAddress(), right.GetDestinationAddress()); cmp != 0 {
		return cmp
	}
	switch {
	case left.Port == nil && right.Port != nil:
		return -1
	case left.Port != nil && right.Port == nil:
		return 1
	case left.Port != nil && right.Port != nil:
		if *left.Port < *right.Port {
			return -1
		}
		if *left.Port > *right.Port {
			return 1
		}
	}
	return 0
}

// compareRealRefs orders one observation identity: the key, then the
// incarnation by length and then bytes, so an observation of the same
// destination under two incarnations is two ordered elements.
func compareRealRefs(left, right *RealRef) int {
	if cmp := compareRealKeys(left.GetKey(), right.GetKey()); cmp != 0 {
		return cmp
	}
	return compareBytes(left.GetIncarnation(), right.GetIncarnation())
}

// compareBytes orders an opaque byte string by length and then by bytes, so a
// 4-byte IPv4 address and a 16-byte IPv6 address cannot collide on a prefix.
func compareBytes(left, right []byte) int {
	if len(left) != len(right) {
		if len(left) < len(right) {
			return -1
		}
		return 1
	}
	for idx := range left {
		if left[idx] != right[idx] {
			if left[idx] < right[idx] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// realKeyText names a key in an error message.
func realKeyText(key *RealKey) string {
	if key.Port != nil {
		return fmt.Sprintf("%x port %d", key.GetDestinationAddress(), *key.Port)
	}
	return fmt.Sprintf("%x", key.GetDestinationAddress())
}

// realRefText names a real identity in an error message.
func realRefText(ref *RealRef) string {
	return fmt.Sprintf("%s incarnation %x", realKeyText(ref.GetKey()), ref.GetIncarnation())
}

// appendBytes writes one length-delimited field.
func appendBytes(body []byte, number protowire.Number, payload []byte) []byte {
	body = protowire.AppendTag(body, number, protowire.BytesType)
	return protowire.AppendBytes(body, payload)
}

// appendVarint writes one varint field.
func appendVarint(body []byte, number protowire.Number, value uint64) []byte {
	body = protowire.AppendTag(body, number, protowire.VarintType)
	return protowire.AppendVarint(body, value)
}
