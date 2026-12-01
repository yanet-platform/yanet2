package l3bpb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
)

// maxNameLength is the F01 name domain: 1..79 ASCII bytes.
const maxNameLength = 79

// maxIdentityLength bounds create permits, policy bytes and other opaque
// identities at the published 256-byte width.
const maxIdentityLength = 256

// incarnationLength is the canonical wire width of an incarnation.
const incarnationLength = 8

// mutationTokenLength is the canonical wire width of a mutation token.
const mutationTokenLength = 16

// maxMetadataLength bounds an operator metadata string in decoded bytes.
const maxMetadataLength = 256

// maxPort is the inclusive upper bound of a decoded port.
const maxPort = 65535

// maxRealWeight is the inclusive upper bound of a configured weight.
const maxRealWeight = 16777215

// maxCursorLength is the published cursor budget.
const maxCursorLength = 1024

// maxPageRecords is the largest accepted page of any read RPC: the published
// ListSessions maximum, which the list RPCs also use.
const maxPageRecords = 1000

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

// validateName checks a writable object name against the F01 domain.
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

// validateIncarnation checks a wire incarnation: canonical 8-byte big-endian
// nonzero uint64.
func validateIncarnation(field string, value []byte) error {
	if len(value) == 0 {
		return errors.New(field + " is required")
	}
	if len(value) != incarnationLength {
		return fmt.Errorf(
			"%s must be %d bytes, got %d",
			field, incarnationLength, len(value),
		)
	}
	if binary.BigEndian.Uint64(value) == 0 {
		return fmt.Errorf("%s must be nonzero", field)
	}
	return nil
}

// validateOptionalIncarnation checks an incarnation that may be omitted but
// must be canonical when present.
func validateOptionalIncarnation(field string, value []byte) error {
	if value == nil {
		return nil
	}
	return validateIncarnation(field, value)
}

// validateMutationToken checks a canonical mutation token: nonzero management
// epoch followed by nonzero record identity, each 8-byte big-endian.
func validateMutationToken(field string, value []byte) error {
	if len(value) == 0 {
		return errors.New(field + " is required")
	}
	if len(value) != mutationTokenLength {
		return fmt.Errorf(
			"%s must be %d bytes, got %d",
			field, mutationTokenLength, len(value),
		)
	}
	if binary.BigEndian.Uint64(value[:8]) == 0 {
		return fmt.Errorf("%s epoch must be nonzero", field)
	}
	if binary.BigEndian.Uint64(value[8:]) == 0 {
		return fmt.Errorf("%s record identity must be nonzero", field)
	}
	return nil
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

// validatePageLimit checks a page size against the published maximum.
func validatePageLimit(limit uint32) error {
	if limit > maxPageRecords {
		return fmt.Errorf("limit must be at most %d", maxPageRecords)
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
	return validateIncarnation("incarnation", m.GetIncarnation())
}

// Validate checks the accepted version fields.
func (m *AcceptedVersion) Validate() error {
	if err := validateUnknown("accepted_version", m); err != nil {
		return err
	}
	if err := validateIncarnation("incarnation", m.GetIncarnation()); err != nil {
		return err
	}
	return validateMutationToken("token", m.GetToken())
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
	return validateIncarnation("incarnation", m.GetIncarnation())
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
	if m.GetSourceTemplateIpv6() != nil {
		if err := m.GetSourceTemplateIpv6().Validate(); err != nil {
			return fmt.Errorf("source_template_ipv6: %w", err)
		}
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

// Validate checks that the native rules belong to the Service policy subset.
func (m *NativeRules) Validate() error {
	if err := validateUnknown("rules", m); err != nil {
		return err
	}
	if len(m.GetRules()) == 0 {
		return errors.New("rules must not be empty")
	}
	counters := map[string]struct{}{}
	for idx, rule := range m.GetRules() {
		if rule == nil {
			return fmt.Errorf("rules[%d] is required", idx)
		}
		if err := validateServiceRule(rule); err != nil {
			return fmt.Errorf("rules[%d]: %w", idx, err)
		}
		counter := rule.GetCounter()
		if _, ok := counters[counter]; ok {
			return fmt.Errorf("rules[%d]: counter duplicates an earlier rule", idx)
		}
		counters[counter] = struct{}{}
	}
	return nil
}

// Validate checks the policy binding and its single policy variant.
func (m *PolicyBinding) Validate() error {
	if err := validateUnknown("policy", m); err != nil {
		return err
	}
	if err := validateIdentity("source", m.GetSource()); err != nil {
		return err
	}
	if err := validateIdentity("key", m.GetKey()); err != nil {
		return err
	}
	if err := validateIdentity("revision", m.GetRevision()); err != nil {
		return err
	}
	switch policy := m.GetPolicy().(type) {
	case *PolicyBinding_Rules:
		if policy.Rules == nil {
			return errors.New("rules is required")
		}
		return policy.Rules.Validate()
	case *PolicyBinding_DenyAll:
		return nil
	default:
		return errors.New("exactly one of rules or deny_all is required")
	}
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
	if err := m.GetVs().Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if err := validateIdentity("chain_id", m.GetChainId()); err != nil {
		return err
	}
	if err := validateIdentity("clock_domain", m.GetClockDomain()); err != nil {
		return err
	}
	if m.GetComplete() != (len(m.GetNextCursor()) == 0) {
		return errors.New("complete must match absence of next_cursor")
	}
	if err := validateCursor(m.GetNextCursor()); err != nil {
		return err
	}
	if len(m.GetRecords()) > maxPageRecords {
		return fmt.Errorf("records must contain at most %d entries", maxPageRecords)
	}
	var front, back []byte
	for idx, record := range m.GetRecords() {
		if err := record.Validate(); err != nil {
			return fmt.Errorf("records[%d]: %w", idx, err)
		}
		if record.GetExpiresAtMs() <= m.GetNowMs() {
			return fmt.Errorf("records[%d]: session has expired at page time", idx)
		}
		layer := &front
		if record.GetLayerRole() == LayerRole_LAYER_ROLE_BACK {
			layer = &back
		}
		if *layer != nil && !bytes.Equal(*layer, record.GetLayerId()) {
			return fmt.Errorf("records[%d]: conflicting identity for the same layer role", idx)
		}
		*layer = record.GetLayerId()
	}
	if front != nil && bytes.Equal(front, back) {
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
	if m.InitialSessionSlots != nil {
		if err := validateCreateSessionSlots(
			"initial_session_slots",
			m.GetInitialSessionSlots(),
		); err != nil {
			return err
		}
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
	return validateMutationToken("expected_token", m.GetExpectedToken())
}

// Validate checks the delete request and its expected token.
func (m *DeleteVirtualServiceRequest) Validate() error {
	if err := validateUnknown("delete_virtual_service", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateMutationToken("expected_token", m.GetExpectedToken())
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
	if err := validateCursor(m.GetCursor()); err != nil {
		return err
	}
	return validatePageLimit(m.GetLimit())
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
	if m.GetConfig() == nil {
		return errors.New("config is required")
	}
	if err := m.GetConfig().Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return validateMutationToken("expected_token", m.GetExpectedToken())
}

// Validate checks the listing cursor and limit.
func (m *ListModuleConfigsRequest) Validate() error {
	if err := validateUnknown("list_module_configs", m); err != nil {
		return err
	}
	if err := validateCursor(m.GetCursor()); err != nil {
		return err
	}
	return validatePageLimit(m.GetLimit())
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
	return validateMutationToken("expected_token", m.GetExpectedToken())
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
	return validateMutationToken("expected_token", m.GetExpectedToken())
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
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if err := validateCursor(m.GetCursor()); err != nil {
		return err
	}
	return validatePageLimit(m.GetLimit())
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
	if err := validateMutationToken("expected_token", m.GetExpectedToken()); err != nil {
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
	return validateMutationToken("expected_token", m.GetExpectedToken())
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
	if err := validateOptionalIncarnation("incarnation", m.Incarnation); err != nil {
		return err
	}
	return validatePageLimit(m.GetLimit())
}

// Validate checks the status query and its cursor.
func (m *GetModuleConfigStatusRequest) Validate() error {
	if err := validateUnknown("get_module_config_status", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if err := validateCursor(m.GetCursor()); err != nil {
		return err
	}
	return validatePageLimit(m.GetLimit())
}

// Validate checks the create request and its permit.
func (m *CreateServiceRequest) Validate() error {
	if err := validateUnknown("create_service", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if m.GetPolicy() == nil {
		return errors.New("policy is required")
	}
	if err := m.GetPolicy().Validate(); err != nil {
		return fmt.Errorf("policy: %w", err)
	}
	return validateIdentity("permit", m.GetPermit())
}

// Validate checks the update request and its expected token.
func (m *UpdateServiceRequest) Validate() error {
	if err := validateUnknown("update_service", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	if m.GetPolicy() == nil {
		return errors.New("policy is required")
	}
	if err := m.GetPolicy().Validate(); err != nil {
		return fmt.Errorf("policy: %w", err)
	}
	return validateMutationToken("expected_token", m.GetExpectedToken())
}

// Validate checks the delete request and its expected token.
func (m *DeleteServiceRequest) Validate() error {
	if err := validateUnknown("delete_service", m); err != nil {
		return err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return err
	}
	return validateMutationToken("expected_token", m.GetExpectedToken())
}

// Validate checks the listing cursor and limit.
func (m *ListServicesRequest) Validate() error {
	if err := validateUnknown("list_services", m); err != nil {
		return err
	}
	if err := validateCursor(m.GetCursor()); err != nil {
		return err
	}
	return validatePageLimit(m.GetLimit())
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
	if err := validateCursor(m.GetCursor()); err != nil {
		return err
	}
	return validatePageLimit(m.GetLimit())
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
	if m.Success == nil {
		return errors.New("success is required")
	}
	if m.GetProbeStartedMs() == 0 {
		return errors.New("probe_started_ms must be nonzero")
	}
	if m.GetProbeCompletedMs() == 0 {
		return errors.New("probe_completed_ms must be nonzero")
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
