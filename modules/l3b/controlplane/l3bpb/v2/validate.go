package l3bpb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"reflect"
	"slices"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
)

// maxNameLength bounds the public name in a v2 catalogue row.
const maxNameLength = 255

// maxIdentityLength bounds tokens, incarnations and other
// opaque identities at the published 256-byte width.
const maxIdentityLength = 256

// maxMetadataLength bounds an operator metadata string in decoded bytes.
const maxMetadataLength = 256

// maxPort is the inclusive upper bound of a decoded port.
const maxPort = 65535

// maxRealWeight is the inclusive upper bound of a configured weight.
const maxRealWeight = 16777215

// maxCursorLength is the published cursor budget.
const maxCursorLength = 1024

// validateUnknown rejects a message that carries fields the reader does not
// know.
//
// A v2 input with an unknown field cannot be interpreted with the meaning its
// sender intended, so the call fails instead of silently applying a subset.
func validateUnknown(field string, message proto.Message) error {
	if message == nil {
		return nil
	}
	if len(message.ProtoReflect().GetUnknown()) > 0 {
		return fmt.Errorf("%s carries unknown fields", field)
	}
	return nil
}

// ValidateObjectName checks a name before a direct call to the authority.
func ValidateObjectName(name string) error {
	return validateName("name", name)
}

// validateName checks the v2 public name grammar.
func validateName(field, name string) error {
	if name == "" {
		return errors.New(field + " is required")
	}
	if len(name) > maxNameLength {
		return fmt.Errorf("%s must be at most %d bytes", field, maxNameLength)
	}
	for idx := range len(name) {
		character := name[idx]
		switch {
		case character >= 'a' && character <= 'z':
		case character >= 'A' && character <= 'Z':
		case character >= '0' && character <= '9':
		case character == '_', character == '.', character == '-':
		default:
			return fmt.Errorf(
				"%s must match [A-Za-z0-9_.-], got %q",
				field, character,
			)
		}
	}
	return nil
}

// validateIdentity checks a bounded opaque identity.
func validateIdentity(field string, value []byte) error {
	if len(value) == 0 {
		return errors.New(field + " is required")
	}
	if len(value) > maxIdentityLength {
		return fmt.Errorf(
			"%s must be at most %d bytes",
			field, maxIdentityLength,
		)
	}
	return nil
}

// validateOptionalIdentity checks an identity that may be omitted but must be
// non-empty and within the published bound when present.
func validateOptionalIdentity(field string, value []byte) error {
	if value == nil {
		return nil
	}
	return validateIdentity(field, value)
}

// validateMetadata checks an optional operator metadata string.
//
// Omission and empty stay empty; the bound is on decoded UTF-8 bytes and a NUL
// is refused because it cannot survive the C hand-off.
func validateMetadata(field, value string) error {
	if value == "" {
		return nil
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s must be valid UTF-8", field)
	}
	if len(value) > maxMetadataLength {
		return fmt.Errorf(
			"%s must be at most %d bytes",
			field, maxMetadataLength,
		)
	}
	for idx := range len(value) {
		if value[idx] == 0 {
			return fmt.Errorf("%s must not contain NUL", field)
		}
	}
	return nil
}

// validateAddress checks an address whose length encodes the family.
func validateAddress(field string, address []byte) error {
	switch len(address) {
	case 4, 16:
		return nil
	default:
		return fmt.Errorf("%s must be 4 or 16 bytes, got %d", field, len(address))
	}
}

// isMappedIPv6 reports an IPv4-mapped IPv6 endpoint.
func isMappedIPv6(address []byte) bool {
	return len(address) == 16 &&
		binary.BigEndian.Uint64(address[:8]) == 0 &&
		binary.BigEndian.Uint32(address[8:12]) == 0x0000ffff
}

// validateVipAddress refuses a mapped IPv6 endpoint in a concrete VIP field.
func validateVipAddress(field string, address []byte) error {
	if err := validateAddress(field, address); err != nil {
		return err
	}
	if isMappedIPv6(address) {
		return fmt.Errorf("%s must not be a mapped IPv6 endpoint", field)
	}
	return nil
}

// validateRealDestination refuses a real endpoint outside DestSet.
//
// DestSet forbids IPv4 0.0.0.0/8, the all-zero IPv6 address and IPv4-mapped
// IPv6 endpoints; loopback and ::1 stay allowed because the published set does
// not exclude them.
func validateRealDestination(field string, address []byte) error {
	if err := validateAddress(field, address); err != nil {
		return err
	}
	if len(address) == 4 {
		if address[0] == 0 {
			return fmt.Errorf("%s must not be inside 0.0.0.0/8", field)
		}
		return nil
	}
	allZero := true
	for _, octet := range address {
		if octet != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return fmt.Errorf("%s must not be the all-zero IPv6 address", field)
	}
	if isMappedIPv6(address) {
		return fmt.Errorf("%s must not be a mapped IPv6 endpoint", field)
	}
	return nil
}

// validatePort checks an optional port domain.
func validatePort(field string, port *uint32) error {
	if port == nil {
		return nil
	}
	if *port > maxPort {
		return fmt.Errorf("%s must be at most %d", field, maxPort)
	}
	return nil
}

// validateWeight checks an optional configured weight domain.
func validateWeight(field string, weight *uint32) error {
	if weight == nil {
		return nil
	}
	if *weight > maxRealWeight {
		return fmt.Errorf("%s must be at most %d", field, maxRealWeight)
	}
	return nil
}

// validateCursor checks the cursor budget; an empty cursor starts a listing.
func validateCursor(cursor []byte) error {
	if len(cursor) > maxCursorLength {
		return fmt.Errorf("cursor must be at most %d bytes", maxCursorLength)
	}
	return nil
}

// maxSessionSlots is the published session-size domain ceiling (2^30).
//
// The publisher rounds a smaller accepted target upward; a value above this
// domain can never be accepted, so the transport rejects it.
const maxSessionSlots = 1 << 30

// validateCreateSessionSlots checks the creation size domain.
//
// An omitted or zero size resolves the profile default and a positive size
// 1..2^30 rounds upward in the publisher, so both zero and a non-power-of-two
// value are valid inputs here.
func validateCreateSessionSlots(field string, slots uint32) error {
	if slots > maxSessionSlots {
		return fmt.Errorf("%s must be at most %d", field, maxSessionSlots)
	}
	return nil
}

// validateResizeSessionSlots checks the resize target domain.
//
// Resize takes a positive target in the same domain; zero rejects, and the
// publisher rounds a larger target upward after comparing the raw value.
func validateResizeSessionSlots(field string, slots uint32) error {
	if slots == 0 {
		return fmt.Errorf("%s must be non-zero", field)
	}
	return validateCreateSessionSlots(field, slots)
}

// validateSessionCeiling checks the per-VS capacity ceiling.
//
// The ceiling is a power of two from 16 to 2^30; zero rejects. It bounds the
// rounded capacity, and a smaller non-power-of-two capacity is still valid.
func validateSessionCeiling(field string, slots uint32) error {
	if slots < 16 || slots&(slots-1) != 0 || slots > maxSessionSlots {
		return fmt.Errorf(
			"%s must be a power of two between 16 and %d",
			field, maxSessionSlots,
		)
	}
	return nil
}

// realKeyIdentity returns the normalized key used to detect duplicate targets.
func realKeyIdentity(key *RealKey) string {
	identity := string(key.GetDestinationAddress())
	if key.Port != nil {
		var encoded [4]byte
		binary.BigEndian.PutUint32(encoded[:], key.GetPort())
		return identity + "\x00" + string(encoded[:])
	}
	return identity + "\x00"
}

// Validate checks the object reference fields.
func (m *ObjectRef) Validate() error {
	if err := validateUnknown("object_ref", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateIdentity("incarnation", m.GetIncarnation())
}

// Validate checks the accepted version fields.
func (m *AcceptedVersion) Validate() error {
	if err := validateUnknown("accepted_version", m); err != nil {
		return err
	}
	if err := validateIdentity("incarnation", m.GetIncarnation()); err != nil {
		return err
	}
	return validateIdentity("token", m.GetToken())
}

// Validate checks the virtual service key.
func (m *VsKey) Validate() error {
	if err := validateUnknown("key", m); err != nil {
		return err
	}
	if err := validateVipAddress("vip", m.GetVip()); err != nil {
		return err
	}
	if m.Protocol != nil {
		switch m.GetProtocol() {
		case Transport_TRANSPORT_TCP, Transport_TRANSPORT_UDP:
		default:
			return errors.New("protocol must be tcp or udp")
		}
	}
	return validatePort("port", m.Port)
}

// Validate checks the real server key.
func (m *RealKey) Validate() error {
	if err := validateUnknown("key", m); err != nil {
		return err
	}
	if err := validateRealDestination(
		"destination_address",
		m.GetDestinationAddress(),
	); err != nil {
		return err
	}
	return validatePort("port", m.Port)
}

// Validate checks the real server reference.
func (m *RealRef) Validate() error {
	if err := validateUnknown("real", m); err != nil {
		return err
	}
	if m.GetKey() == nil {
		return errors.New("key is required")
	}
	if err := m.GetKey().Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	return validateIdentity("incarnation", m.GetIncarnation())
}

// Validate checks the IPv6 source template.
func (m *Ipv6SourceTemplate) Validate() error {
	if err := validateUnknown("source_template_ipv6", m); err != nil {
		return err
	}
	if err := validateAddress("address", m.GetAddress()); err != nil {
		return err
	}
	if len(m.GetAddress()) != 16 {
		return errors.New("address must be 16 bytes")
	}
	if m.PrefixLength != nil && m.GetPrefixLength() > 128 {
		return fmt.Errorf("prefix_length must be at most %d", 128)
	}
	return nil
}

// IPv6Source resolves the fixed bytes and the first client byte for an
// already structurally valid policy. The splice can end at the address edge.
func IPv6Source(base []byte, template *Ipv6SourceTemplate) ([16]byte, int) {
	var address [16]byte
	copy(address[:], base)
	// The default splice starts at byte eight. A template moves the splice
	// past its prefix and keeps the base suffix through prefix length 80.
	start := 8
	if template != nil {
		prefix := uint32(128)
		if template.PrefixLength != nil {
			prefix = template.GetPrefixLength()
		}
		start = int((prefix + 7) / 8)
		if prefix <= 80 {
			copy(address[:14], template.GetAddress())
		} else {
			copy(address[:], template.GetAddress())
		}
	}
	return address, start
}

// validateIPv6Source checks every possible four-byte client contribution.
func validateIPv6Source(base []byte, template *Ipv6SourceTemplate) error {
	address, start := IPv6Source(base, template)
	if start == 0 || address[0] == 0xff {
		return errors.New("ipv6 tunnel source can be multicast")
	}
	// Each spliced byte is independent. A forbidden prefix is reachable
	// exactly when every fixed byte in that prefix matches.
	end := min(start+4, len(address))
	clear(address[start:end])
	if address == [16]byte{} {
		return errors.New("ipv6 tunnel source can be unspecified")
	}
	for _, idx := range []int{10, 11} {
		if start <= idx && idx < end {
			address[idx] = 0xff
		}
	}
	if isMappedIPv6(address[:]) {
		return errors.New("ipv6 tunnel source can be IPv4-mapped")
	}
	return nil
}

// Validate checks the writable real server.
func (m *Real) Validate() error {
	if err := validateUnknown("real", m); err != nil {
		return err
	}
	if m.GetKey() == nil {
		return errors.New("key is required")
	}
	if err := m.GetKey().Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	if err := validateWeight("initial_weight", m.InitialWeight); err != nil {
		return err
	}
	if err := validateMetadata("metadata", m.GetMetadata()); err != nil {
		return err
	}
	return nil
}

// Validate checks that the wrapper and each member are present and unique.
func (m *RealList) Validate() error {
	if err := validateUnknown("reals", m); err != nil {
		return err
	}
	keys := map[string]bool{}
	for idx, member := range m.GetMembers() {
		if member == nil {
			return fmt.Errorf("members[%d] is required", idx)
		}
		if err := member.Validate(); err != nil {
			return fmt.Errorf("members[%d]: %w", idx, err)
		}
		identity := realKeyIdentity(member.GetKey())
		if keys[identity] {
			return fmt.Errorf("members[%d] duplicates an earlier key", idx)
		}
		keys[identity] = true
	}
	return nil
}

// Validate checks that each binding member is present and unique.
func (m *BindingList) Validate() error {
	if err := validateUnknown("bindings", m); err != nil {
		return err
	}
	identities := map[string]bool{}
	for idx, member := range m.GetMembers() {
		if member == nil {
			return fmt.Errorf("members[%d] is required", idx)
		}
		if err := member.Validate(); err != nil {
			return fmt.Errorf("members[%d]: %w", idx, err)
		}
		identity := member.GetName() + "\x00" + string(member.GetIncarnation())
		if identities[identity] {
			return fmt.Errorf("members[%d] duplicates an earlier binding", idx)
		}
		identities[identity] = true
	}
	return nil
}

// Validate checks the timeout container for unknown fields.
//
// Every child is optional: absence inherits and an explicit zero is retained,
// so only a field this version does not know is rejected.
func (m *SessionTimeouts) Validate() error {
	return validateUnknown("session_timeouts", m)
}

// Validate checks the virtual service writable block.
//
// Dormant sources still require valid structure. With IPv6 members, every
// possible client contribution must produce an admissible IPv6 source.
func (m *VirtualService) Validate() error {
	if err := validateUnknown("vs", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if m.GetKey() == nil {
		return errors.New("key is required")
	}
	if err := m.GetKey().Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	if m.GetParent() == nil {
		return errors.New("parent is required")
	}
	if err := m.GetParent().Validate(); err != nil {
		return fmt.Errorf("parent: %w", err)
	}
	if m.GetReals() == nil {
		return errors.New("reals is required")
	}
	if err := m.GetReals().Validate(); err != nil {
		return fmt.Errorf("reals: %w", err)
	}
	if timeouts := m.GetSessionTimeouts(); timeouts != nil {
		if err := timeouts.Validate(); err != nil {
			return fmt.Errorf("session_timeouts: %w", err)
		}
	}
	// Create and full replacement select a scheduler explicitly; absence is
	// not a request for a default.
	if m.Scheduler == nil {
		return errors.New("scheduler is required")
	}
	switch m.GetScheduler() {
	case Scheduler_SCHEDULER_WRR,
		Scheduler_SCHEDULER_HASH,
		Scheduler_SCHEDULER_WLC:
	default:
		return errors.New("scheduler must be wrr, hash or wlc")
	}
	if m.WlcPower != nil && m.GetWlcPower() > 100 {
		return errors.New("wlc_power must be at most 100")
	}
	// OPS acts on actual UDP sessions only, so a TCP-only service cannot
	// enable it.
	if m.GetOps() && m.GetKey().Protocol != nil &&
		m.GetKey().GetProtocol() == Transport_TRANSPORT_TCP {
		return errors.New("ops requires UDP traffic; a tcp-only service rejects it")
	}
	if m.Encapsulation != nil {
		switch m.GetEncapsulation() {
		case Encapsulation_ENCAPSULATION_IPIP,
			Encapsulation_ENCAPSULATION_GRE:
		default:
			return errors.New("encapsulation must be ipip or gre")
		}
	}
	if m.SourceBaseIpv4 != nil && len(m.GetSourceBaseIpv4()) != 4 {
		return errors.New("source_base_ipv4 must be 4 bytes")
	}
	if m.SourceBaseIpv6 != nil && len(m.GetSourceBaseIpv6()) != 16 {
		return errors.New("source_base_ipv6 must be 16 bytes")
	}
	if m.SourceOverrideIpv4 != nil && len(m.GetSourceOverrideIpv4()) != 4 {
		return errors.New("source_override_ipv4 must be 4 bytes")
	}
	for _, member := range m.GetReals().GetMembers() {
		if len(member.GetKey().GetDestinationAddress()) != 4 {
			continue
		}
		field, source := "source_base_ipv4", m.GetSourceBaseIpv4()
		if m.SourceOverrideIpv4 != nil {
			field, source = "source_override_ipv4", m.GetSourceOverrideIpv4()
		}
		// An omitted base selects 0.0.0.0.
		if source == nil || source[0] == 0 || (source[0] >= 224 && source[0] <= 239) ||
			bytes.Equal(source, []byte{255, 255, 255, 255}) {
			return fmt.Errorf("%s must not be in 0.0.0.0/8 or 224.0.0.0/4 or equal 255.255.255.255", field)
		}
		break
	}
	if m.GetSourceTemplateIpv6() != nil {
		if err := m.GetSourceTemplateIpv6().Validate(); err != nil {
			return fmt.Errorf("source_template_ipv6: %w", err)
		}
	}
	for _, member := range m.GetReals().GetMembers() {
		if len(member.GetKey().GetDestinationAddress()) != 16 {
			continue
		}
		if err := validateIPv6Source(m.GetSourceBaseIpv6(), m.GetSourceTemplateIpv6()); err != nil {
			if m.GetSourceTemplateIpv6() != nil {
				return fmt.Errorf("source_template_ipv6: %w", err)
			}
			return fmt.Errorf("source_base_ipv6: %w", err)
		}
		break
	}
	if m.MaxSessionSlots != nil {
		if err := validateSessionCeiling(
			"max_session_slots",
			m.GetMaxSessionSlots(),
		); err != nil {
			return err
		}
	}
	return validateMetadata("metadata", m.GetMetadata())
}

// Validate checks the module configuration writable block.
func (m *ModuleConfig) Validate() error {
	if err := validateUnknown("config", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if m.GetBindings() == nil {
		return errors.New("bindings is required")
	}
	if err := m.GetBindings().Validate(); err != nil {
		return err
	}
	return validateMetadata("metadata", m.GetMetadata())
}

// Validate checks the real server state change and its operation value.
func (m *SetState) Validate() error {
	if err := validateUnknown("target", m); err != nil {
		return err
	}
	if m.GetReal() == nil {
		return errors.New("real is required")
	}
	if err := m.GetReal().Validate(); err != nil {
		return fmt.Errorf("real: %w", err)
	}
	if m.Enabled == nil {
		return errors.New("enabled is required")
	}
	return nil
}

// Validate checks the real server weight change and its operation value.
func (m *SetWeight) Validate() error {
	if err := validateUnknown("target", m); err != nil {
		return err
	}
	if m.GetReal() == nil {
		return errors.New("real is required")
	}
	if err := m.GetReal().Validate(); err != nil {
		return fmt.Errorf("real: %w", err)
	}
	if m.Weight == nil {
		return errors.New("weight is required")
	}
	return validateWeight("weight", m.Weight)
}

// Validate checks the session key family, transport and port pairing.
func (m *SessionKey) Validate() error {
	if err := validateUnknown("key", m); err != nil {
		return err
	}
	switch m.GetProtocol() {
	case Transport_TRANSPORT_TCP, Transport_TRANSPORT_UDP:
	default:
		return errors.New("protocol must be TCP or UDP")
	}
	if err := validateAddress("client", m.GetClient()); err != nil {
		return err
	}
	if err := validateVipAddress("vip", m.GetVip()); err != nil {
		return err
	}
	if len(m.GetClient()) != len(m.GetVip()) {
		return errors.New("client and vip must share one address family")
	}
	if (m.ClientPort == nil) != (m.VipPort == nil) {
		return errors.New("client_port and vip_port are both present or both absent")
	}
	if err := validatePort("client_port", m.ClientPort); err != nil {
		return err
	}
	return validatePort("vip_port", m.VipPort)
}

// Validate checks the session record identity and its real.
func (m *SessionRecord) Validate() error {
	if err := validateUnknown("records", m); err != nil {
		return err
	}
	if m.GetKey() == nil {
		return errors.New("key is required")
	}
	if err := m.GetKey().Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	if m.GetReal() == nil {
		return errors.New("real is required")
	}
	if err := m.GetReal().Validate(); err != nil {
		return fmt.Errorf("real: %w", err)
	}
	if err := validateIdentity("layer_id", m.GetLayerId()); err != nil {
		return err
	}
	if m.TcpClass != nil {
		if m.GetKey().GetProtocol() != Transport_TRANSPORT_TCP {
			return errors.New("tcp_class requires TCP")
		}
		switch m.GetTcpClass() {
		case TcpClass_TCP_CLASS_SYN, TcpClass_TCP_CLASS_ESTABLISHED, TcpClass_TCP_CLASS_TIME_WAIT:
		default:
			return errors.New("invalid tcp_class")
		}
	}
	switch m.GetLayerRole() {
	case LayerRole_LAYER_ROLE_FRONT, LayerRole_LAYER_ROLE_BACK:
		return nil
	default:
		return errors.New("layer_role must be front or back")
	}
}

// Validate checks the complete readback page without modifying its rows or cursor.
func (m *SessionPage) Validate() error {
	if m == nil {
		return errors.New("session page is required")
	}
	if err := validateUnknown("session_page", m); err != nil {
		return err
	}
	end := m.GetEnd()
	if end == nil || end.GetComplete() != (len(end.GetNextCursor()) == 0) {
		return errors.New("complete must match absence of next_cursor")
	}
	if err := validateUnknown("end", end); err != nil {
		return err
	}
	if err := validateCursor(end.GetNextCursor()); err != nil {
		return err
	}
	if m.GetScope() == nil {
		return errors.New("session scope is required")
	}
	if err := m.GetScope().Validate(); err != nil {
		return fmt.Errorf("scope: %w", err)
	}
	if m.GetScanBudget() == 0 {
		return errors.New("scan_budget is required")
	}
	var examined uint64
	for idx, batch := range m.GetBatches() {
		if err := batch.Validate(); err != nil {
			return fmt.Errorf("batches[%d]: %w", idx, err)
		}
		scope := m.GetScope()
		if scope.GetVs() != nil && !proto.Equal(scope.GetVs(), batch.GetVs()) ||
			scope.GetService() != nil && !proto.Equal(scope.GetService(), batch.GetService()) ||
			scope.GetModule() != nil && !proto.Equal(scope.GetModule(), batch.GetModule()) {
			return fmt.Errorf("batches[%d]: outside requested scope", idx)
		}
		examined += uint64(batch.GetExaminedSlots())
	}
	if examined > uint64(m.GetScanBudget()) {
		return errors.New("scan budget exceeded")
	}
	return nil
}

// Validate checks the layer and clock evidence even on an empty scan.
func (m *SessionBatch) Validate() error {
	if err := validateUnknown("session_batch", m); err != nil {
		return err
	}
	if err := m.GetVs().Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if err := m.GetService().Validate(); err != nil {
		return fmt.Errorf("service: %w", err)
	}
	if module := m.GetModule(); module != nil {
		if err := module.Validate(); err != nil {
			return fmt.Errorf("module: %w", err)
		}
	}
	if err := m.GetAccepted().Validate(); err != nil {
		return fmt.Errorf("accepted: %w", err)
	}
	if !bytes.Equal(m.GetVs().GetIncarnation(), m.GetAccepted().GetIncarnation()) {
		return errors.New("wrong accepted incarnation")
	}
	observations := m.GetObservations()
	if err := validateUnknown("observations", observations); err != nil {
		return err
	}
	if err := validateIdentity("generation", observations.GetGeneration()); err != nil {
		return err
	}
	if observations.ObservedAtMs == nil {
		return errors.New("observed_at_ms is required")
	}
	for idx, gap := range observations.GetUnavailable() {
		if gap == nil || gap.GetProjection() <= Include_INCLUDE_UNSPECIFIED || gap.GetProjection() > Include_INCLUDE_TRAFFIC || gap.GetReason() == "" {
			return fmt.Errorf("unavailable[%d]: valid projection and reason are required", idx)
		}
		if err := validateUnknown("observation gap", gap); err != nil {
			return err
		}
	}
	if m.NowMs == nil {
		return errors.New("now_ms is required")
	}
	if err := validateIdentity("chain_id", m.GetChainId()); err != nil {
		return err
	}
	if err := validateIdentity("clock_domain", m.GetClockDomain()); err != nil {
		return err
	}
	front, back := m.GetFrontLayerId(), m.GetBackLayerId()
	if err := validateIdentity("front_layer_id", front); err != nil {
		return err
	}
	if m.BackLayerId != nil {
		if err := validateIdentity("back_layer_id", back); err != nil {
			return err
		}
	}
	if uint64(len(m.GetRecords())) > uint64(m.GetExaminedSlots()) {
		return errors.New("more records than examined slots")
	}
	for idx, record := range m.GetRecords() {
		if err := record.Validate(); err != nil {
			return fmt.Errorf("records[%d]: %w", idx, err)
		}
		if record.GetCreatedAtMs() > m.GetNowMs() {
			return fmt.Errorf("records[%d]: creation is after observation", idx)
		}
		if record.GetExpiresAtMs() <= m.GetNowMs() {
			return fmt.Errorf("records[%d]: session has expired at page time", idx)
		}
		layer := front
		if record.GetLayerRole() == LayerRole_LAYER_ROLE_BACK {
			layer = back
		}
		if !bytes.Equal(layer, record.GetLayerId()) {
			return fmt.Errorf("records[%d]: conflicting identity for the same layer role", idx)
		}
	}
	if bytes.Equal(front, back) {
		return errors.New("front and back share one layer identity")
	}
	return nil
}

// Validate checks the create permit request.
func (m *PrepareCreateRequest) Validate() error {
	if err := validateUnknown("prepare_create", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if m.Kind == nil {
		return errors.New("kind is required")
	}
	switch m.GetKind() {
	case Kind_KIND_SERVICE,
		Kind_KIND_VIRTUAL_SERVICE,
		Kind_KIND_MODULE_CONFIG:
	default:
		return errors.New("kind must name a creatable object class")
	}
	if m.ResolveIncarnation != nil && len(m.ResolveIncarnation) != 32 {
		return errors.New("resolve_incarnation must contain a planned identity of 32 bytes")
	}
	return nil
}

// Validate checks the create request and its permit.
func (m *CreateVirtualServiceRequest) Validate() error {
	if err := validateUnknown("create_virtual_service", m); err != nil {
		return err
	}
	if m.GetVs() == nil {
		return errors.New("vs is required")
	}
	if err := m.GetVs().Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if err := validateIdentity("permit", m.GetPermit()); err != nil {
		return err
	}
	return validateInitialSlots(m.InitialSessionSlots, m.GetVs().GetMaxSessionSlots())
}

func validateInitialSlots(slots *uint32, ceiling uint32) error {
	if slots == nil {
		return nil
	}
	initial := *slots
	if err := validateCreateSessionSlots("initial_session_slots", initial); err != nil {
		return err
	}
	// A zero initial size is resolved by the publisher using its profile.
	if initial != 0 && ceiling != 0 && max(uint32(16), uint32(1)<<bits.Len32(initial-1)) > ceiling {
		return errors.New("rounded initial_session_slots exceeds max_session_slots")
	}
	return nil
}

// Validate checks the update request, its expected token and the capacity
// that every update has to restate.
func (m *UpdateVirtualServiceRequest) Validate() error {
	if err := validateUnknown("update_virtual_service", m); err != nil {
		return err
	}
	if m.GetVs() == nil {
		return errors.New("vs is required")
	}
	if err := m.GetVs().Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if m.GetVs().MaxSessionSlots == nil {
		return errors.New("vs: max_session_slots is required on update")
	}
	return validateIdentity("expected_token", m.GetExpectedToken())
}

// Validate checks the delete request and its expected token.
func (m *DeleteVirtualServiceRequest) Validate() error {
	if err := validateUnknown("delete_virtual_service", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateIdentity("expected_token", m.GetExpectedToken())
}

// Validate checks each supplied pin. A missing ancestor is unrestricted.
func (m *ListScope) Validate() error {
	if m == nil {
		return nil
	}
	if err := validateUnknown("scope", m); err != nil {
		return err
	}
	if module := m.GetModule(); module != nil {
		if err := module.Validate(); err != nil {
			return fmt.Errorf("module: %w", err)
		}
	}
	if service := m.GetService(); service != nil {
		if err := service.Validate(); err != nil {
			return fmt.Errorf("service: %w", err)
		}
	}
	if vs := m.GetVs(); vs != nil {
		if err := vs.Validate(); err != nil {
			return fmt.Errorf("vs: %w", err)
		}
	}
	return nil
}

func validateList(scope *ListScope, include []Include, cursor []byte) error {
	if err := scope.Validate(); err != nil {
		return fmt.Errorf("scope: %w", err)
	}
	seen := map[Include]bool{}
	for idx, group := range include {
		if group <= Include_INCLUDE_UNSPECIFIED || group > Include_INCLUDE_TRAFFIC || seen[group] {
			return fmt.Errorf("include[%d]: invalid or repeated projection", idx)
		}
		seen[group] = true
	}
	return validateCursor(cursor)
}

// Validate rejects malformed hierarchy pins before the scan begins.
func (m *ListRealsRequest) Validate() error {
	if err := validateUnknown("list_reals", m); err != nil {
		return err
	}
	return validateList(m.GetScope(), m.GetInclude(), m.GetCursor())
}

// Validate checks the parent filter and paging bounds.
func (m *ListVirtualServicesRequest) Validate() error {
	if err := validateUnknown("list_virtual_services", m); err != nil {
		return err
	}
	if parent := m.GetParent(); parent != nil {
		if err := parent.Validate(); err != nil {
			return fmt.Errorf("parent: %w", err)
		}
	}
	return validateList(&ListScope{Module: m.GetModule()}, m.GetInclude(), m.GetCursor())
}

// Validate checks the create request and its permit.
func (m *CreateModuleConfigRequest) Validate() error {
	if err := validateUnknown("create_module_config", m); err != nil {
		return err
	}
	if m.GetConfig() == nil {
		return errors.New("config is required")
	}
	if err := m.GetConfig().Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return validateIdentity("permit", m.GetPermit())
}

// Validate checks the update request and its expected token.
func (m *UpdateModuleConfigRequest) Validate() error {
	if err := validateUnknown("update_module_config", m); err != nil {
		return err
	}
	if m.GetExpectedPublication() != nil || m.AdmitBeforeMs != nil {
		if len(m.GetExpectedPublication()) != 32 || m.GetAdmitBeforeMs() == 0 {
			return errors.New("admission requires publication and deadline")
		}
	}
	if m.GetConfig() == nil {
		return errors.New("config is required")
	}
	if err := m.GetConfig().Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return validateIdentity("expected_token", m.GetExpectedToken())
}

// Validate checks the listing cursor and limit.
func (m *ListModuleConfigsRequest) Validate() error {
	if err := validateUnknown("list_module_configs", m); err != nil {
		return err
	}
	return validateList(&ListScope{Module: m.GetModule()}, m.GetInclude(), m.GetCursor())
}

// Validate checks the state change request and its targets.
func (m *UpdateRealServerStateRequest) Validate() error {
	if err := validateUnknown("update_real_server_state", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if len(m.GetTargets()) == 0 {
		return errors.New("targets must not be empty")
	}
	keys := map[string]bool{}
	for idx, target := range m.GetTargets() {
		if target == nil {
			return fmt.Errorf("targets[%d] is required", idx)
		}
		if err := target.Validate(); err != nil {
			return fmt.Errorf("targets[%d]: %w", idx, err)
		}
		identity := realKeyIdentity(target.GetReal().GetKey())
		if keys[identity] {
			return fmt.Errorf("targets[%d] duplicates an earlier key", idx)
		}
		keys[identity] = true
	}
	return validateIdentity("expected_token", m.GetExpectedToken())
}

// Validate checks the weight change request and its targets.
func (m *UpdateRealServerWeightRequest) Validate() error {
	if err := validateUnknown("update_real_server_weight", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if len(m.GetTargets()) == 0 {
		return errors.New("targets must not be empty")
	}
	keys := map[string]bool{}
	for idx, target := range m.GetTargets() {
		if target == nil {
			return fmt.Errorf("targets[%d] is required", idx)
		}
		if err := target.Validate(); err != nil {
			return fmt.Errorf("targets[%d]: %w", idx, err)
		}
		identity := realKeyIdentity(target.GetReal().GetKey())
		if keys[identity] {
			return fmt.Errorf("targets[%d] duplicates an earlier key", idx)
		}
		keys[identity] = true
	}
	return validateIdentity("expected_token", m.GetExpectedToken())
}

// Validate checks the object name and the page cursor.
func (m *GetVirtualServiceRequest) Validate() error {
	if err := validateUnknown("get_virtual_service", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateCursor(m.GetCursor())
}

// Validate checks the object name, cursor and record limit.
func (m *ListSessionsRequest) Validate() error {
	if err := validateUnknown("list_sessions", m); err != nil {
		return err
	}
	scope := m.GetScope()
	switch {
	case scope != nil:
		if m.GetName() != "" || m.GetAll() || (scope.GetModule() == nil && scope.GetService() == nil && scope.GetVs() == nil) {
			return errors.New("scope must select a hierarchy without name or all")
		}
	case m.GetAll():
		if m.GetName() != "" {
			return errors.New("all conflicts with name")
		}
	default:
		if err := validateName("name", m.GetName()); err != nil {
			return err
		}
	}
	return validateList(scope, m.GetInclude(), m.GetCursor())
}

// Validate checks the object name and the page cursor.
func (m *GetModuleConfigRequest) Validate() error {
	if err := validateUnknown("get_module_config", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateCursor(m.GetCursor())
}

// Validate checks the resize request and its requested capacity.
func (m *ResizeVirtualServiceSessionsRequest) Validate() error {
	if err := validateUnknown("resize_virtual_service_sessions", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if err := validateIdentity("expected_token", m.GetExpectedToken()); err != nil {
		return err
	}
	if m.NewSlots == nil {
		return errors.New("new_slots is required")
	}
	return validateResizeSessionSlots("new_slots", m.GetNewSlots())
}

// Validate checks the delete request and its expected token.
func (m *DeleteModuleConfigRequest) Validate() error {
	if err := validateUnknown("delete_module_config", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateIdentity("expected_token", m.GetExpectedToken())
}

// Validate checks the status query and its cursor.
func (m *GetVirtualServiceStatusRequest) Validate() error {
	if err := validateUnknown("get_virtual_service_status", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if err := validateCursor(m.GetCursor()); err != nil {
		return err
	}
	return validateOptionalIdentity("incarnation", m.Incarnation)
}

// Validate checks the status query and its cursor.
func (m *GetModuleConfigStatusRequest) Validate() error {
	if err := validateUnknown("get_module_config_status", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateCursor(m.GetCursor())
}

// Validate checks the create request and its permit.
func (m *CreateServiceRequest) Validate() error {
	if err := validateUnknown("create_service", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateIdentity("permit", m.GetPermit())
}

// Validate checks the delete request and its expected token.
func (m *DeleteServiceRequest) Validate() error {
	if err := validateUnknown("delete_service", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateIdentity("expected_token", m.GetExpectedToken())
}

// Validate checks the listing cursor and limit.
func (m *ListServicesRequest) Validate() error {
	if err := validateUnknown("list_services", m); err != nil {
		return err
	}
	return validateList(&ListScope{Module: m.GetModule()}, m.GetInclude(), m.GetCursor())
}

// Validate checks the object name and the page cursor.
func (m *GetServiceRequest) Validate() error {
	if err := validateUnknown("get_service", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateCursor(m.GetCursor())
}

// Validate checks the status query and its cursor.
func (m *GetServiceStatusRequest) Validate() error {
	if err := validateUnknown("get_service_status", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateCursor(m.GetCursor())
}

// Validate checks the health context identity and its sequence.
func (m *HealthContext) Validate() error {
	if err := validateUnknown("context", m); err != nil {
		return err
	}
	if err := validateIdentity("assignment_id", m.GetAssignmentId()); err != nil {
		return err
	}
	if err := validateIdentity("activation_id", m.GetActivationId()); err != nil {
		return err
	}
	if err := validateIdentity("stream_id", m.GetStreamId()); err != nil {
		return err
	}
	if err := validateIdentity("config_revision", m.GetConfigRevision()); err != nil {
		return err
	}
	if m.GetSeq() == 0 {
		return errors.New("seq starts at 1")
	}
	return nil
}

// Validate checks the checker evidence identities and its time window.
func (m *CheckerEvidence) Validate() error {
	if err := validateUnknown("checks", m); err != nil {
		return err
	}
	if m.GetVs() == nil {
		return errors.New("vs is required")
	}
	if err := m.GetVs().Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if m.GetReal() == nil {
		return errors.New("real is required")
	}
	if err := m.GetReal().Validate(); err != nil {
		return fmt.Errorf("real: %w", err)
	}
	if err := validateIdentity("checker_id", m.GetCheckerId()); err != nil {
		return err
	}
	if err := validateIdentity("probe_id", m.GetProbeId()); err != nil {
		return err
	}
	if m.GetProbeCompletedMs() < m.GetProbeStartedMs() {
		return errors.New("probe_completed_ms precedes probe_started_ms")
	}
	return nil
}

// Validate checks the stream open request identities.
func (m *OpenHealthStreamRequest) Validate() error {
	if err := validateUnknown("open_health_stream", m); err != nil {
		return err
	}
	if err := validateIdentity("assignment_id", m.GetAssignmentId()); err != nil {
		return err
	}
	return validateIdentity("activation_id", m.GetActivationId())
}

// Validate checks the complete view submission.
func (m *SubmitHealthViewRequest) Validate() error {
	if err := validateUnknown("submit_health_view", m); err != nil {
		return err
	}
	if m.GetContext() == nil {
		return errors.New("context is required")
	}
	if err := m.GetContext().Validate(); err != nil {
		return fmt.Errorf("context: %w", err)
	}
	for idx, check := range m.GetChecks() {
		if check == nil {
			return fmt.Errorf("checks[%d] is required", idx)
		}
		if err := check.Validate(); err != nil {
			return fmt.Errorf("checks[%d]: %w", idx, err)
		}
	}
	return nil
}

// Validate checks the delta submission.
func (m *SubmitHealthDeltaRequest) Validate() error {
	if err := validateUnknown("submit_health_delta", m); err != nil {
		return err
	}
	if m.GetContext() == nil {
		return errors.New("context is required")
	}
	if err := m.GetContext().Validate(); err != nil {
		return fmt.Errorf("context: %w", err)
	}
	for idx, check := range m.GetChecks() {
		if check == nil {
			return fmt.Errorf("checks[%d] is required", idx)
		}
		if err := check.Validate(); err != nil {
			return fmt.Errorf("checks[%d]: %w", idx, err)
		}
	}
	return nil
}

// Validate checks the heartbeat context.
func (m *HeartbeatHealthRequest) Validate() error {
	if err := validateUnknown("heartbeat_health", m); err != nil {
		return err
	}
	if m.GetContext() == nil {
		return errors.New("context is required")
	}
	return m.GetContext().Validate()
}

// Validate checks the outcome query context.
func (m *GetHealthOutcomeRequest) Validate() error {
	if err := validateUnknown("get_health_outcome", m); err != nil {
		return err
	}
	if m.GetContext() == nil {
		return errors.New("context is required")
	}
	return m.GetContext().Validate()
}

// Validate checks the binding, version and legacy override.
func (m *StageRealRequest) Validate() error {
	if err := validateUnknown("stage_real", m); err != nil {
		return err
	}
	if err := validateName("module", m.GetModule()); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if err := validateIdentity("expected_token", m.GetExpectedToken()); err != nil {
		return err
	}
	if err := validateIdentity("module_incarnation", m.GetModuleIncarnation()); err != nil {
		return err
	}
	if err := m.GetTarget().Validate(); err != nil {
		return err
	}
	if m.Weight != nil && !m.Target.GetEnabled() {
		return errors.New("disabled real cannot have a weight override")
	}
	return validateWeight("weight", m.Weight)
}

// Validate rejects unsupported flush options.
func (m *FlushRealsRequest) Validate() error {
	return validateUnknown("flush_reals", m)
}

// Validate checks the original attempt identity used after a lost reply.
func (m *GetTransactionRequest) Validate() error {
	if err := validateUnknown("get_transaction", m); err != nil {
		return err
	}
	return validateAttempt(m.GetTransactionId(), m.GetServerEpoch())
}

func validateAttempt(id, epoch []byte) error {
	if err := validateIdentity("transaction_id", id); err != nil {
		return err
	}
	return validateIdentity("server_epoch", epoch)
}

// Validate checks a name in its own object namespace.
func (m *TransactionTarget) Validate() error {
	if err := validateUnknown("target", m); err != nil {
		return err
	}
	return (&PrepareCreateRequest{Kind: m.GetKind().Enum(), Name: m.GetName()}).Validate()
}

// Validate rejects ambiguous probe results before any permits are issued.
func (m *GetTransactionContextRequest) Validate() error {
	if err := validateUnknown("transaction_context", m); err != nil {
		return err
	}
	type key struct {
		kind Kind
		name string
	}
	seen := map[key]bool{}
	for idx, probe := range m.GetProbes() {
		if err := validateUnknown("probe", probe); err != nil {
			return fmt.Errorf("probes[%d]: %w", idx, err)
		}
		target := probe.GetTarget()
		if err := target.Validate(); err != nil {
			return fmt.Errorf("probes[%d].target: %w", idx, err)
		}
		identity := key{target.GetKind(), target.GetName()}
		if seen[identity] {
			return fmt.Errorf("probes[%d]: duplicate target", idx)
		}
		seen[identity] = true
		if probe.ResolveIncarnation != nil {
			if probe.GetRecreateFrom() != nil {
				return fmt.Errorf("probes[%d]: cannot resolve and recreate together", idx)
			}
			if err := validateIdentity("resolve_incarnation", probe.GetResolveIncarnation()); err != nil {
				return fmt.Errorf("probes[%d]: %w", idx, err)
			}
		}
		if original := probe.GetRecreateFrom(); original != nil {
			if err := original.Validate(); err != nil {
				return fmt.Errorf("probes[%d].recreate_from: %w", idx, err)
			}
		}
	}
	return nil
}

// Validate checks the batch envelope and original preconditions.
// The publisher checks expiry against its clock and the final object graph.
func (m *CommitTransactionRequest) Validate() error {
	if err := validateUnknown("commit_transaction", m); err != nil {
		return err
	}
	if err := validateAttempt(m.GetTransactionId(), m.GetServerEpoch()); err != nil {
		return err
	}
	if m.GetExpiresAtMs() == 0 {
		return errors.New("expires_at_ms is required")
	}
	if len(m.GetChanges()) == 0 {
		return errors.New("changes are required")
	}
	type targetKey struct {
		kind Kind
		name string
	}
	targets := map[targetKey]*transactionEdits{}
	for idx, change := range m.GetChanges() {
		target := change.GetTarget()
		key := targetKey{target.GetKind(), target.GetName()}
		edits := targets[key]
		if edits == nil {
			edits = &transactionEdits{expected: change.GetExpected(), properties: map[transactionEdit]bool{}}
			targets[key] = edits
		} else if !proto.Equal(edits.expected, change.GetExpected()) {
			return fmt.Errorf("changes[%d]: inconsistent original accepted version", idx)
		}
		if err := change.validate(edits); err != nil {
			return fmt.Errorf("changes[%d]: %w", idx, err)
		}
		if edits.ceiling != 0 && edits.resize > edits.ceiling {
			return fmt.Errorf("changes[%d]: resize_slots exceeds replacement max_session_slots", idx)
		}
	}
	return nil
}

type transactionEdit struct {
	property, endpoint string
}

type transactionEdits struct {
	expected   *AcceptedVersion
	exclusive  bool
	properties map[transactionEdit]bool
	reals      map[string]*RealRef
	members    map[string]bool
	resize     uint32
	ceiling    uint32
}

func (m *transactionEdits) claimReal(property string, real *RealRef) error {
	key := realKeyIdentity(real.Key)
	if m.members != nil && !m.members[key] {
		return fmt.Errorf("%s edit: real absent from replacement", property)
	}
	if previous := m.reals[key]; previous != nil && !proto.Equal(previous, real) {
		return errors.New("inconsistent original real incarnation")
	}
	if m.reals == nil {
		m.reals = map[string]*RealRef{}
	}
	m.reals[key] = real
	return m.claim(property, real.Key)
}

func (m *transactionEdits) claim(property string, key *RealKey) error {
	edit := transactionEdit{property: property}
	if key != nil {
		if m.members != nil && (property == "add_real" || property == "remove_real") {
			return errors.New("replacement defines the entire real collection")
		}
		edit.endpoint = realKeyIdentity(key)
		for _, other := range []string{"remove_real", "add_real", "weight", "admin", "initial_states", "recreate_reals"} {
			if property == "add_real" && other == "remove_real" {
				continue
			}
			if other == property || (property == "weight" && other == "admin") || (property == "admin" && other == "weight") {
				continue
			}
			if m.properties[transactionEdit{other, edit.endpoint}] {
				return fmt.Errorf("conflicting %s and %s edits", property, other)
			}
		}
	}
	if m.properties[edit] {
		return fmt.Errorf("duplicate %s edit", property)
	}
	m.properties[edit] = true
	return nil
}

// Validate requires a typed operation under the right object kind.
func (m *TransactionChange) Validate() error {
	return m.validate(&transactionEdits{properties: map[transactionEdit]bool{}})
}

func (m *TransactionChange) validate(seen *transactionEdits) error {
	if err := validateUnknown("change", m); err != nil {
		return err
	}
	target := m.GetTarget()
	if err := target.Validate(); err != nil {
		return fmt.Errorf("target: %w", err)
	}
	if m.Operation == nil || reflect.ValueOf(m.Operation).IsNil() {
		return errors.New("operation is required")
	}
	if m.GetCreate() != nil {
		if m.GetExpected() != nil {
			return errors.New("create requires absence")
		}
	} else if err := m.GetExpected().Validate(); err != nil {
		return fmt.Errorf("expected: %w", err)
	}
	exclusive := m.GetDelete() != nil || m.GetCreate() != nil || m.GetRecreate() != nil
	if seen.exclusive || (exclusive && len(seen.properties) != 0) {
		return errors.New("duplicate or conflicting object operations")
	}
	seen.exclusive = exclusive
	switch operation := m.GetOperation().(type) {
	case *TransactionChange_Delete:
		if operation.Delete == nil {
			return errors.New("delete is required")
		}
		if err := validateUnknown("delete", operation.Delete); err != nil {
			return err
		}
		return seen.claim("delete", nil)
	case *TransactionChange_Create, *TransactionChange_Recreate:
		create := m.GetCreate()
		if create == nil {
			create = m.GetRecreate()
		}
		if err := validateUnknown("create", create); err != nil {
			return err
		}
		grant := create.GetGrant()
		if err := validateUnknown("grant", grant); err != nil {
			return err
		}
		if err := validateIdentity("permit", grant.GetPermit()); err != nil {
			return err
		}
		if err := validateIdentity("planned_incarnation", grant.GetPlannedIncarnation()); err != nil {
			return err
		}
		if grant.GetExpiresAtMs() == 0 || bytes.Equal(grant.GetPlannedIncarnation(), m.GetExpected().GetIncarnation()) {
			return errors.New("fresh creation grant is required")
		}
		return seen.validateDescriptor(target, create.GetDescriptor_(), true)
	case *TransactionChange_Replace:
		return seen.validateDescriptor(target, operation.Replace, false)
	}
	if target.GetKind() != Kind_KIND_VIRTUAL_SERVICE {
		return errors.New("operation requires a virtual service")
	}
	switch operation := m.GetOperation().(type) {
	case *TransactionChange_AddReal:
		if err := validateUnknown("add_real", operation.AddReal); err != nil {
			return err
		}
		real := operation.AddReal.GetReal()
		if err := real.Validate(); err != nil {
			return err
		}
		if operation.AddReal.GetAdminEnabled() && seen.properties[transactionEdit{"remove_real", realKeyIdentity(real.Key)}] {
			return errors.New("recreated real must start disabled")
		}
		return seen.claim("add_real", real.Key)
	case *TransactionChange_RemoveReal:
		if err := operation.RemoveReal.Validate(); err != nil {
			return err
		}
		return seen.claim("remove_real", operation.RemoveReal.Key)
	case *TransactionChange_SetAdmin:
		if err := operation.SetAdmin.Validate(); err != nil {
			return err
		}
		return seen.claimReal("admin", operation.SetAdmin.Real)
	case *TransactionChange_SetPermanentWeight:
		if err := operation.SetPermanentWeight.Validate(); err != nil {
			return err
		}
		return seen.claimReal("weight", operation.SetPermanentWeight.Real)
	case *TransactionChange_ResizeSlots:
		if err := validateResizeSessionSlots("resize_slots", operation.ResizeSlots); err != nil {
			return err
		}
		seen.resize = operation.ResizeSlots
		return seen.claim("resize", nil)
	default:
		return errors.New("operation is required")
	}
}

func (m *transactionEdits) validateDescriptor(target *TransactionTarget, descriptor *ObjectDescriptor, creating bool) error {
	if err := m.claim("descriptor", nil); err != nil {
		return err
	}
	return m.checkDescriptor(target, descriptor, creating, false)
}

func (m *transactionEdits) checkDescriptor(target *TransactionTarget, descriptor *ObjectDescriptor, creating, inventory bool) error {
	if err := validateUnknown("descriptor", descriptor); err != nil {
		return err
	}
	if descriptor == nil || descriptor.Value == nil || reflect.ValueOf(descriptor.Value).IsNil() {
		return errors.New("descriptor value is required")
	}
	switch target.GetKind() {
	case Kind_KIND_SERVICE:
		service := descriptor.GetService()
		if err := validateUnknown("service", service); err != nil {
			return err
		}
		if inventory && service != nil && service.PolicyRef == nil && len(service.PolicyRevision) == 0 {
			return nil
		}
		if err := service.GetPolicyRef().Validate(); err != nil {
			return fmt.Errorf("policy_ref: %w", err)
		}
		return validateIdentity("policy_revision", service.GetPolicyRevision())
	case Kind_KIND_MODULE_CONFIG:
		module := descriptor.GetModule()
		if err := validateUnknown("module", module); err != nil {
			return err
		}
		if module == nil {
			return errors.New("module descriptor is required")
		}
		seen := map[string]bool{}
		for idx, service := range module.GetServices() {
			if err := service.Validate(); err != nil {
				return fmt.Errorf("services[%d]: %w", idx, err)
			}
			if seen[service.GetName()] {
				return fmt.Errorf("services[%d]: duplicate reference", idx)
			}
			seen[service.GetName()] = true
		}
		return validateMetadata("metadata", module.GetMetadata())
	default:
		vs := descriptor.GetVs()
		if err := validateUnknown("vs", vs); err != nil {
			return err
		}
		if vs.GetConfig().GetName() != target.GetName() {
			return errors.New("VS descriptor must match target")
		}
		if err := vs.GetConfig().Validate(); err != nil {
			return fmt.Errorf("config: %w", err)
		}
		if inventory && vs.InitialSessionSlots == nil {
			return errors.New("inventory requires initial_session_slots")
		}
		if vs.InitialSessionSlots != nil {
			if !creating && !inventory {
				return errors.New("initial_session_slots applies only to creation")
			}
			if err := validateInitialSlots(vs.InitialSessionSlots, vs.Config.GetMaxSessionSlots()); err != nil {
				return err
			}
		}
		if inventory && (len(vs.InitialStates) != 0 || len(vs.RecreateReals) != 0) {
			return errors.New("initial_states and recreate_reals are not valid in inventory")
		}
		if creating && (len(vs.PermanentWeights) != 0 || len(vs.AdministrativeStates) != 0 || len(vs.RecreateReals) != 0) {
			return errors.New("existing real edits require replacement")
		}
		for edit := range m.properties {
			if edit.property == "add_real" || edit.property == "remove_real" {
				return errors.New("replacement defines the entire real collection")
			}
		}
		members := map[string]bool{}
		for _, real := range vs.Config.GetReals().GetMembers() {
			members[realKeyIdentity(real.Key)] = true
		}
		for key := range m.reals {
			if !members[key] {
				return errors.New("edited real absent from replacement")
			}
		}
		m.members = members
		m.ceiling = vs.Config.GetMaxSessionSlots()
		for idx, state := range vs.InitialStates {
			if err := validateUnknown("initial_state", state); err != nil {
				return err
			}
			if err := state.GetKey().Validate(); err != nil {
				return fmt.Errorf("initial_states[%d]: %w", idx, err)
			}
			if state.Enabled == nil || !members[realKeyIdentity(state.Key)] {
				return fmt.Errorf("initial_states[%d]: require enabled and a configured real", idx)
			}
			if err := m.claim("initial_states", state.Key); err != nil {
				return err
			}
		}
		for idx, real := range vs.RecreateReals {
			if err := real.Validate(); err != nil {
				return fmt.Errorf("recreate_reals[%d]: %w", idx, err)
			}
			if err := m.claimReal("recreate_reals", real); err != nil {
				return err
			}
		}
		if inventory && (len(vs.PermanentWeights) != len(members) || len(vs.AdministrativeStates) != len(members)) {
			return errors.New("inventory requires weight and administrative state for each real")
		}
		for idx, weight := range vs.GetPermanentWeights() {
			if err := weight.Validate(); err != nil {
				return fmt.Errorf("permanent_weights[%d]: %w", idx, err)
			}
			if err := m.claimReal("weight", weight.Real); err != nil {
				return err
			}
		}
		for idx, state := range vs.GetAdministrativeStates() {
			if err := state.Validate(); err != nil {
				return fmt.Errorf("administrative_states[%d]: %w", idx, err)
			}
			if err := m.claimReal("admin", state.Real); err != nil {
				return err
			}
		}
		return nil
	}
}

func validateInventoryEnd(scope, expected *ListScope, end *PageEnd, cursor []byte, count int, limit uint32) error {
	if expected == nil {
		expected = &ListScope{}
	}
	if scope == nil || scope.Validate() != nil || !proto.Equal(scope, expected) {
		return errors.New("wrong inventory scope")
	}
	if end == nil || validateUnknown("end", end) != nil || end.Complete != (len(end.NextCursor) == 0) || !end.Complete && bytes.Equal(cursor, end.NextCursor) {
		return errors.New("invalid inventory continuation")
	}
	if limit != 0 && count > int(limit) {
		return errors.New("inventory limit exceeded")
	}
	return validateCursor(end.NextCursor)
}

func matchesPin(pin, ref *ObjectRef) bool { return pin == nil || proto.Equal(pin, ref) }

func matchesModule(pin, ref *ObjectRef, observations *Observations, field string) bool {
	if pin == nil || ref != nil {
		return matchesPin(pin, ref)
	}
	for _, gap := range observations.GetUnavailable() {
		if gap.GetField() == field {
			return true
		}
	}
	return false
}

// ValidatePage checks the raw hierarchy before any client-side filtering.
func (m *InventoryPage) ValidatePage(kind Kind, scope *ListScope, cursor []byte, limit uint32, include []Include) error {
	if err := validateInventoryEnd(m.GetScope(), scope, m.GetEnd(), cursor, len(m.GetMembers()), limit); err != nil {
		return err
	}
	if err := validateUnknown("inventory", m); err != nil {
		return err
	}
	var generation []byte
	seen := map[string]bool{}
	for idx, row := range m.Members {
		ref := &ObjectRef{Name: row.GetName(), Incarnation: row.GetIncarnation()}
		if ref.Validate() != nil || validateIdentity("token", row.GetAcceptedToken()) != nil || seen[ref.Name] {
			return fmt.Errorf("members[%d]: invalid or duplicate identity", idx)
		}
		seen[ref.Name] = true
		if err := validateUnknown("member", row); err != nil {
			return err
		}
		if row.Module != nil && row.Module.Validate() != nil || row.Service != nil && row.Service.Validate() != nil {
			return fmt.Errorf("members[%d]: invalid parent", idx)
		}
		if kind == Kind_KIND_MODULE_CONFIG {
			if row.Module != nil || row.Service != nil || !matchesPin(scope.GetModule(), ref) {
				return fmt.Errorf("members[%d]: wrong module", idx)
			}
		} else if !matchesModule(scope.GetModule(), row.Module, row.Observations, "module") || (kind == Kind_KIND_VIRTUAL_SERVICE) != (row.Service != nil) || !matchesPin(scope.GetService(), row.Service) {
			return fmt.Errorf("members[%d]: wrong hierarchy", idx)
		}
		if (row.Configuration != nil) != slices.Contains(include, Include_INCLUDE_CONFIGURATION) {
			return errors.New("wrong configuration projection")
		}
		if config := row.Configuration; config != nil {
			edits := transactionEdits{properties: map[transactionEdit]bool{}}
			if err := edits.checkDescriptor(&TransactionTarget{Kind: kind, Name: row.Name}, config, false, true); err != nil {
				return fmt.Errorf("members[%d]: %w", idx, err)
			}
			if kind == Kind_KIND_VIRTUAL_SERVICE && !proto.Equal(config.GetVs().GetConfig().GetParent(), row.Service) {
				return fmt.Errorf("members[%d]: wrong VS configuration", idx)
			}
		}
		if err := validateInventoryObservation(kind, row.Observations, include, &generation); err != nil {
			return err
		}
	}
	return nil
}

func wantsRuntime(include []Include) bool {
	return slices.Contains(include, Include_INCLUDE_RUNTIME) || slices.Contains(include, Include_INCLUDE_READINESS)
}

func validateInventoryObservation(kind Kind, observation *Observations, include []Include, generation *[]byte) error {
	if (observation != nil) != (len(include) > 0) {
		return errors.New("wrong observation projection")
	}
	if observation == nil {
		return nil
	}
	if err := validateUnknown("observations", observation); err != nil {
		return err
	}
	if validateIdentity("generation", observation.Generation) != nil || observation.ObservedAtMs == nil {
		return errors.New("missing inventory provenance")
	}
	if *generation != nil && !bytes.Equal(*generation, observation.Generation) {
		return errors.New("mixed inventory generations")
	}
	if observation.Adoption < 0 || observation.Adoption > Adoption_ADOPTION_NOT_APPLICABLE {
		return errors.New("invalid adoption")
	}
	*generation = observation.Generation
	for _, gap := range observation.Unavailable {
		if !slices.Contains(include, gap.GetProjection()) || gap.GetProjection() <= Include_INCLUDE_UNSPECIFIED || gap.GetProjection() > Include_INCLUDE_TRAFFIC || gap.GetReason() == "" || validateUnknown("gap", gap) != nil {
			return errors.New("invalid observation gap")
		}
	}
	ready := slices.Contains(include, Include_INCLUDE_READINESS)
	announce := slices.Contains(include, Include_INCLUDE_ANNOUNCEMENT)
	aggregate := kind != Kind_KIND_UNSPECIFIED
	if (observation.Policy != PolicyState_POLICY_STATE_UNSPECIFIED) != ready || observation.Policy < 0 || observation.Policy > PolicyState_POLICY_STATE_UNKNOWN {
		return errors.New("wrong policy projection")
	}
	if !wantsRuntime(include) && (observation.Adoption != 0 || observation.Services != nil ||
		observation.VirtualServices != nil || observation.Reals != nil || observation.EnabledReals != nil ||
		observation.HealthyReals != nil || observation.ActiveReals != nil || observation.Vips != nil) {
		return errors.New("unexpected runtime observations")
	}
	if (!ready || !aggregate) && observation.ReadyVips != nil || (!announce || !aggregate) && observation.AnnouncedVips != nil {
		return errors.New("unexpected VIP counts")
	}
	vips := observation.VipStatus
	if (!aggregate || !ready && !announce) && len(vips) != 0 {
		return errors.New("unexpected VIP observations")
	}
	if aggregate && (ready || announce) {
		if kind == Kind_KIND_VIRTUAL_SERVICE && len(vips) != 1 || observation.Vips != nil && int(*observation.Vips) != len(vips) {
			return errors.New("inconsistent VIP observations")
		}
		seen := map[string]bool{}
		for _, vip := range vips {
			if validateVipAddress("vip", vip.GetVip()) != nil || validateUnknown("vip_status", vip) != nil || seen[string(vip.Vip)] {
				return errors.New("invalid or duplicate VIP observation")
			}
			seen[string(vip.Vip)] = true
			if (vip.Ready != nil || len(vip.ReadinessReasons) != 0) != ready {
				return errors.New("wrong VIP readiness projection")
			}
			reported := vip.Announced != nil || vip.Handoff != 0 || vip.HandoffAtMs != nil || vip.AnnouncementUnavailableReason != ""
			if reported != announce || vip.Handoff < 0 || vip.Handoff > AnnouncementAction_ANNOUNCEMENT_ACTION_WITHDRAW {
				return errors.New("wrong VIP announcement projection")
			}
		}
	}
	runtime := observation.Runtime
	if (runtime != nil) != (kind == Kind_KIND_VIRTUAL_SERVICE && wantsRuntime(include)) {
		return errors.New("wrong VS runtime projection")
	}
	if runtime == nil {
		return nil
	}
	if !bytes.Equal(runtime.Publication, observation.Generation) || validateUnknown("runtime", runtime) != nil || runtime.GetFrontOccupiedSlots() > runtime.FrontSlots {
		return errors.New("invalid VS runtime")
	}
	if cleanup := runtime.Cleanup; cleanup != nil {
		if validateUnknown("cleanup", cleanup) != nil || !validAvailability(cleanup.Availability) ||
			cleanup.Phase < 0 || cleanup.Phase > CleanupPhase_CLEANUP_PHASE_RECLAMATION ||
			len(cleanup.Provenance) != 0 && !bytes.Equal(cleanup.Provenance, observation.Generation) {
			return errors.New("invalid cleanup observation")
		}
	}
	if wlc := runtime.Wlc; wlc != nil {
		if validateUnknown("wlc", wlc) != nil || !validAvailability(wlc.Availability) ||
			wlc.Adoption < 0 || wlc.Adoption > Adoption_ADOPTION_NOT_APPLICABLE ||
			wlc.Mode < Scheduler_SCHEDULER_WRR || wlc.Mode > Scheduler_SCHEDULER_WLC ||
			wlc.Freshness < 0 || wlc.Freshness > WlcFreshness_WLC_FRESHNESS_FALLBACK {
			return errors.New("invalid WLC observation")
		}
	}
	if (len(runtime.Readiness) != 0) != ready {
		return errors.New("wrong readiness projection")
	}
	scopes := map[ReadinessScope]bool{}
	for _, group := range runtime.Readiness {
		if group.GetScope() <= 0 || group.Scope > ReadinessScope_READINESS_SCOPE_SERVING || scopes[group.Scope] || validateUnknown("readiness", group) != nil {
			return errors.New("invalid readiness scope")
		}
		scopes[group.Scope] = true
		if !validAvailability(group.Availability) || (group.Ready != nil) != (group.Availability == Availability_AVAILABILITY_AVAILABLE) ||
			group.Ready != nil && !bytes.Equal(group.Provenance, observation.Generation) {
			return errors.New("invalid readiness evidence")
		}
	}
	return nil
}

func validAvailability(value Availability) bool {
	return value >= Availability_AVAILABILITY_AVAILABLE && value <= Availability_AVAILABILITY_NOT_APPLICABLE
}

func validateRealRuntime(row *RealRow) error {
	runtime := row.Runtime
	if validateUnknown("runtime", runtime) != nil || !proto.Equal(runtime.Real, row.Real) ||
		len(runtime.Publication) == 0 || !bytes.Equal(runtime.Publication, row.Observations.GetGeneration()) {
		return errors.New("invalid real runtime")
	}
	if runtime.AdminEnabled == nil || runtime.Health != Availability_AVAILABILITY_AVAILABLE && runtime.Health != Availability_AVAILABILITY_UNAVAILABLE {
		return errors.New("invalid real administrative or health state")
	}
	if runtime.GetSelectorWeight() > maxRealWeight ||
		runtime.GetConfiguredWeight() > maxRealWeight || runtime.GetPermanentWeight() > maxRealWeight || runtime.GetTemporaryWeight() > maxRealWeight {
		return errors.New("invalid real weight")
	}
	if quorum := runtime.Quorum; quorum != nil {
		if validateUnknown("quorum", quorum) != nil || validateIdentity("assignment_id", quorum.AssignmentId) != nil ||
			validateIdentity("config_revision", quorum.ConfigRevision) != nil || validateIdentity("checker_id", quorum.CheckerId) != nil ||
			quorum.GetWeight() > maxRealWeight || (quorum.Weight == nil) != (quorum.DeadlineMs == nil) {
			return errors.New("invalid quorum observation")
		}
	}
	return nil
}

// ValidatePage verifies the VS incarnation and endpoint on each real row.
func (m *ListRealsResponse) ValidatePage(request *ListRealsRequest) error {
	scope := request.GetScope()
	if err := validateInventoryEnd(m.GetScope(), scope, m.GetEnd(), request.GetCursor(), len(m.GetRows()), request.GetLimit()); err != nil {
		return err
	}
	if err := validateUnknown("reals", m); err != nil {
		return err
	}
	type identity struct{ vs, key string }
	seen := map[identity]bool{}
	parents := map[string]*RealRow{}
	incarnations := map[string]string{}
	include := request.GetInclude()
	var generation []byte
	for idx, row := range m.Rows {
		hierarchy := row.GetHierarchy()
		if hierarchy.Validate() != nil || hierarchy.GetService() == nil || hierarchy.GetVs() == nil || !matchesModule(scope.GetModule(), hierarchy.Module, row.Observations, "hierarchy.module") || !matchesPin(scope.GetService(), hierarchy.Service) || !matchesPin(scope.GetVs(), hierarchy.Vs) {
			return fmt.Errorf("rows[%d]: wrong hierarchy", idx)
		}
		if row.AcceptedVs.Validate() != nil || !bytes.Equal(hierarchy.Vs.Incarnation, row.AcceptedVs.Incarnation) || row.Real.Validate() != nil || row.VsKey.Validate() != nil {
			return fmt.Errorf("rows[%d]: invalid real identity", idx)
		}
		if err := validateUnknown("real row", row); err != nil {
			return err
		}
		key := identity{string(hierarchy.Vs.Incarnation), realKeyIdentity(row.Real.Key)}
		if incarnation, ok := incarnations[hierarchy.Vs.Name]; ok && incarnation != key.vs {
			return errors.New("multiple incarnations of the same VS")
		}
		incarnations[hierarchy.Vs.Name] = key.vs
		if first := parents[key.vs]; first != nil && (!proto.Equal(first.Hierarchy, hierarchy) || !proto.Equal(first.VsKey, row.VsKey) || !proto.Equal(first.AcceptedVs, row.AcceptedVs)) {
			return errors.New("inconsistent VS evidence")
		}
		parents[key.vs] = row
		if seen[key] {
			return errors.New("duplicate real")
		}
		seen[key] = true
		if (row.Configuration != nil) != slices.Contains(include, Include_INCLUDE_CONFIGURATION) || (row.Runtime != nil) != wantsRuntime(include) {
			return errors.New("wrong real projection")
		}
		if row.Configuration != nil && (row.Configuration.Validate() != nil || !proto.Equal(row.Configuration.Key, row.Real.Key)) {
			return fmt.Errorf("rows[%d]: mismatched real", idx)
		}
		if row.Runtime != nil {
			if err := validateRealRuntime(row); err != nil {
				return fmt.Errorf("rows[%d]: %w", idx, err)
			}
		}
		if err := validateInventoryObservation(Kind_KIND_UNSPECIFIED, row.Observations, include, &generation); err != nil {
			return err
		}
	}
	return nil
}
