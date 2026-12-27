package l3bfb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"unicode/utf8"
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
	identity := string(key.DestinationAddressBytes())
	if key.Port() != nil {
		var encoded [4]byte
		binary.BigEndian.PutUint32(encoded[:], *key.Port())
		return identity + "\x00" + string(encoded[:])
	}
	return identity + "\x00"
}

// Validate checks the object reference fields.
func (m *ObjectRef) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateIdentity("incarnation", m.IncarnationBytes())
}

// Validate checks the accepted version fields.
func (m *AcceptedVersion) Validate() error {
	if err := validateIdentity("incarnation", m.IncarnationBytes()); err != nil {
		return err
	}
	return validateIdentity("token", m.TokenBytes())
}

// Validate checks the virtual service key.
func (m *VsKey) Validate() error {
	if err := validateVipAddress("vip", m.VipBytes()); err != nil {
		return err
	}
	if m.Protocol() != nil {
		switch *m.Protocol() {
		case TransportTcp, TransportUdp:
		default:
			return errors.New("protocol must be tcp or udp")
		}
	}
	return validatePort("port", m.Port())
}

// Validate checks the real server key.
func (m *RealKey) Validate() error {
	if err := validateRealDestination(
		"destination_address",
		m.DestinationAddressBytes(),
	); err != nil {
		return err
	}
	return validatePort("port", m.Port())
}

// Validate checks the real server reference.
func (m *RealRef) Validate() error {
	if m.Key(nil) == nil {
		return errors.New("key is required")
	}
	if err := m.Key(nil).Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	return validateIdentity("incarnation", m.IncarnationBytes())
}

// Validate checks the IPv6 source template.
func (m *Ipv6SourceTemplate) Validate() error {
	if err := validateAddress("address", m.AddressBytes()); err != nil {
		return err
	}
	if len(m.AddressBytes()) != 16 {
		return errors.New("address must be 16 bytes")
	}
	if m.PrefixLength() != nil && *m.PrefixLength() > 128 {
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
		if template.PrefixLength() != nil {
			prefix = *template.PrefixLength()
		}
		start = int((prefix + 7) / 8)
		if prefix <= 80 {
			copy(address[:14], template.AddressBytes())
		} else {
			copy(address[:], template.AddressBytes())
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
	if m.Key(nil) == nil {
		return errors.New("key is required")
	}
	if err := m.Key(nil).Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	if err := validateWeight("initial_weight", m.InitialWeight()); err != nil {
		return err
	}
	if err := validateMetadata("metadata", string(m.Metadata())); err != nil {
		return err
	}
	return nil
}

// Validate checks that the wrapper and each member are present and unique.
func (m *RealList) Validate() error {
	keys := map[string]bool{}
	var member Real
	for idx := range m.MembersLength() {
		m.Members(&member, idx)
		if err := member.Validate(); err != nil {
			return fmt.Errorf("members[%d]: %w", idx, err)
		}
		identity := realKeyIdentity(member.Key(nil))
		if keys[identity] {
			return fmt.Errorf("members[%d] duplicates an earlier key", idx)
		}
		keys[identity] = true
	}
	return nil
}

// Validate checks that each binding member is present and unique.
func (m *BindingList) Validate() error {
	identities := map[string]bool{}
	var member ObjectRef
	for idx := range m.MembersLength() {
		m.Members(&member, idx)
		if err := member.Validate(); err != nil {
			return fmt.Errorf("members[%d]: %w", idx, err)
		}
		identity := string(member.Name()) + "\x00" + string(member.IncarnationBytes())
		if identities[identity] {
			return fmt.Errorf("members[%d] duplicates an earlier binding", idx)
		}
		identities[identity] = true
	}
	return nil
}

// Validate checks the virtual service writable block.
//
// Dormant sources still require valid structure. With IPv6 members, every
// possible client contribution must produce an admissible IPv6 source.
func (m *VirtualService) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	if m.Key(nil) == nil {
		return errors.New("key is required")
	}
	if err := m.Key(nil).Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	if m.Parent(nil) == nil {
		return errors.New("parent is required")
	}
	if err := m.Parent(nil).Validate(); err != nil {
		return fmt.Errorf("parent: %w", err)
	}
	if m.Reals(nil) == nil {
		return errors.New("reals is required")
	}
	if err := m.Reals(nil).Validate(); err != nil {
		return fmt.Errorf("reals: %w", err)
	}
	// Create and full replacement select a scheduler explicitly; absence is
	// not a request for a default.
	if m.Scheduler() == nil {
		return errors.New("scheduler is required")
	}
	switch *m.Scheduler() {
	case SchedulerWrr,
		SchedulerHash,
		SchedulerWlc:
	default:
		return errors.New("scheduler must be wrr, hash or wlc")
	}
	if m.WlcPower() != nil && *m.WlcPower() > 100 {
		return errors.New("wlc_power must be at most 100")
	}
	// OPS acts on actual UDP sessions only, so a TCP-only service cannot
	// enable it.
	if ops, protocol := m.Ops(), m.Key(nil).Protocol(); ops != nil && *ops && protocol != nil && *protocol == TransportTcp {
		return errors.New("ops requires UDP traffic; a tcp-only service rejects it")
	}
	if m.Encapsulation() != nil {
		switch *m.Encapsulation() {
		case EncapsulationIpip,
			EncapsulationGre:
		default:
			return errors.New("encapsulation must be ipip or gre")
		}
	}
	if m.SourceBaseIpv4Bytes() != nil && len(m.SourceBaseIpv4Bytes()) != 4 {
		return errors.New("source_base_ipv4 must be 4 bytes")
	}
	if m.SourceBaseIpv6Bytes() != nil && len(m.SourceBaseIpv6Bytes()) != 16 {
		return errors.New("source_base_ipv6 must be 16 bytes")
	}
	if m.SourceOverrideIpv4Bytes() != nil && len(m.SourceOverrideIpv4Bytes()) != 4 {
		return errors.New("source_override_ipv4 must be 4 bytes")
	}
	reals := m.Reals(nil)
	var member Real
	for idx := range reals.MembersLength() {
		reals.Members(&member, idx)
		if len(member.Key(nil).DestinationAddressBytes()) != 4 {
			continue
		}
		field, source := "source_base_ipv4", m.SourceBaseIpv4Bytes()
		if m.SourceOverrideIpv4Bytes() != nil {
			field, source = "source_override_ipv4", m.SourceOverrideIpv4Bytes()
		}
		// An omitted base selects 0.0.0.0.
		if source == nil || source[0] == 0 || (source[0] >= 224 && source[0] <= 239) ||
			bytes.Equal(source, []byte{255, 255, 255, 255}) {
			return fmt.Errorf("%s must not be in 0.0.0.0/8 or 224.0.0.0/4 or equal 255.255.255.255", field)
		}
		break
	}
	if m.SourceTemplateIpv6(nil) != nil {
		if err := m.SourceTemplateIpv6(nil).Validate(); err != nil {
			return fmt.Errorf("source_template_ipv6: %w", err)
		}
	}
	for idx := range reals.MembersLength() {
		reals.Members(&member, idx)
		if len(member.Key(nil).DestinationAddressBytes()) != 16 {
			continue
		}
		if err := validateIPv6Source(m.SourceBaseIpv6Bytes(), m.SourceTemplateIpv6(nil)); err != nil {
			if m.SourceTemplateIpv6(nil) != nil {
				return fmt.Errorf("source_template_ipv6: %w", err)
			}
			return fmt.Errorf("source_base_ipv6: %w", err)
		}
		break
	}
	if m.MaxSessionSlots() != nil {
		if err := validateSessionCeiling(
			"max_session_slots",
			*m.MaxSessionSlots(),
		); err != nil {
			return err
		}
	}
	return validateMetadata("metadata", string(m.Metadata()))
}

// Validate checks the module configuration writable block.
func (m *ModuleConfig) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	if m.Bindings(nil) == nil {
		return errors.New("bindings is required")
	}
	if err := m.Bindings(nil).Validate(); err != nil {
		return err
	}
	return validateMetadata("metadata", string(m.Metadata()))
}

// Validate checks the real server state change and its operation value.
func (m *SetState) Validate() error {
	if m.Real(nil) == nil {
		return errors.New("real is required")
	}
	if err := m.Real(nil).Validate(); err != nil {
		return fmt.Errorf("real: %w", err)
	}
	if m.Enabled() == nil {
		return errors.New("enabled is required")
	}
	return nil
}

// Validate checks the real server weight change and its operation value.
func (m *SetWeight) Validate() error {
	if m.Real(nil) == nil {
		return errors.New("real is required")
	}
	if err := m.Real(nil).Validate(); err != nil {
		return fmt.Errorf("real: %w", err)
	}
	if m.Weight() == nil {
		return errors.New("weight is required")
	}
	return validateWeight("weight", m.Weight())
}

// Validate checks the session key family, transport and port pairing.
func (m *SessionKey) Validate() error {
	switch m.Protocol() {
	case TransportTcp, TransportUdp:
	default:
		return errors.New("protocol must be TCP or UDP")
	}
	if err := validateAddress("client", m.ClientBytes()); err != nil {
		return err
	}
	if err := validateVipAddress("vip", m.VipBytes()); err != nil {
		return err
	}
	if len(m.ClientBytes()) != len(m.VipBytes()) {
		return errors.New("client and vip must share one address family")
	}
	if (m.ClientPort() == nil) != (m.VipPort() == nil) {
		return errors.New("client_port and vip_port are both present or both absent")
	}
	if err := validatePort("client_port", m.ClientPort()); err != nil {
		return err
	}
	return validatePort("vip_port", m.VipPort())
}

// Validate checks the session record identity and its real.
func (m *SessionRecord) Validate() error {
	if m.Key(nil) == nil {
		return errors.New("key is required")
	}
	if err := m.Key(nil).Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	if m.Real(nil) == nil {
		return errors.New("real is required")
	}
	if err := m.Real(nil).Validate(); err != nil {
		return fmt.Errorf("real: %w", err)
	}
	if err := validateIdentity("layer_id", m.LayerIdBytes()); err != nil {
		return err
	}
	switch m.LayerRole() {
	case LayerRoleFront, LayerRoleBack:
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
	if m.Vs(nil) == nil {
		return errors.New("vs is required")
	}
	if err := m.Vs(nil).Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if err := validateIdentity("chain_id", m.ChainIdBytes()); err != nil {
		return err
	}
	if err := validateIdentity("clock_domain", m.ClockDomainBytes()); err != nil {
		return err
	}
	if m.Complete() != (len(m.NextCursorBytes()) == 0) {
		return errors.New("complete must match absence of next_cursor")
	}
	if err := validateCursor(m.NextCursorBytes()); err != nil {
		return err
	}
	var front, back []byte
	var record SessionRecord
	for idx := range m.RecordsLength() {
		m.Records(&record, idx)
		if err := record.Validate(); err != nil {
			return fmt.Errorf("records[%d]: %w", idx, err)
		}
		if record.ExpiresAtMs() <= m.NowMs() {
			return fmt.Errorf("records[%d]: session has expired at page time", idx)
		}
		layer := &front
		if record.LayerRole() == LayerRoleBack {
			layer = &back
		}
		if *layer != nil && !bytes.Equal(*layer, record.LayerIdBytes()) {
			return fmt.Errorf("records[%d]: conflicting identity for the same layer role", idx)
		}
		*layer = record.LayerIdBytes()
	}
	if front != nil && bytes.Equal(front, back) {
		return errors.New("front and back share one layer identity")
	}
	return nil
}

// Validate checks the create permit request.
func (m *PrepareCreateRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	if m.Kind() == nil {
		return errors.New("kind is required")
	}
	switch *m.Kind() {
	case KindService,
		KindVirtualService,
		KindModuleConfig:
	default:
		return errors.New("kind must name a creatable object class")
	}
	if m.ResolveIncarnationBytes() != nil && m.ResolveIncarnationLength() != 32 {
		return errors.New("resolve_incarnation must contain a planned identity of 32 bytes")
	}
	return nil
}

// Validate checks the create request and its permit.
func (m *CreateVirtualServiceRequest) Validate() error {
	if m.Vs(nil) == nil {
		return errors.New("vs is required")
	}
	if err := m.Vs(nil).Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if err := validateIdentity("permit", m.PermitBytes()); err != nil {
		return err
	}
	if m.InitialSessionSlots() != nil {
		initial := *m.InitialSessionSlots()
		if err := validateCreateSessionSlots(
			"initial_session_slots",
			initial,
		); err != nil {
			return err
		}
		// A zero initial size is resolved by the publisher using its profile.
		if ceiling := m.Vs(nil).MaxSessionSlots(); initial != 0 && ceiling != nil {
			rounded := max(uint32(16), uint32(1)<<bits.Len32(initial-1))
			if rounded > *ceiling {
				return errors.New("rounded initial_session_slots exceeds max_session_slots")
			}
		}
	}
	return nil
}

// Validate checks the update request, its expected token and the capacity
// that every update has to restate.
func (m *UpdateVirtualServiceRequest) Validate() error {
	if m.Vs(nil) == nil {
		return errors.New("vs is required")
	}
	if err := m.Vs(nil).Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if m.Vs(nil).MaxSessionSlots() == nil {
		return errors.New("vs: max_session_slots is required on update")
	}
	return validateIdentity("expected_token", m.ExpectedTokenBytes())
}

// Validate checks the delete request and its expected token.
func (m *DeleteVirtualServiceRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateIdentity("expected_token", m.ExpectedTokenBytes())
}

// Validate checks the parent filter and paging bounds.
func (m *ListVirtualServicesRequest) Validate() error {
	if parent := m.Parent(nil); parent != nil {
		if err := parent.Validate(); err != nil {
			return fmt.Errorf("parent: %w", err)
		}
	}
	return validateCursor(m.CursorBytes())
}

// Validate checks the create request and its permit.
func (m *CreateModuleConfigRequest) Validate() error {
	if m.Config(nil) == nil {
		return errors.New("config is required")
	}
	if err := m.Config(nil).Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return validateIdentity("permit", m.PermitBytes())
}

// Validate checks the update request and its expected token.
func (m *UpdateModuleConfigRequest) Validate() error {
	if m.ExpectedPublicationBytes() != nil || m.AdmitBeforeMs() != nil {
		if len(m.ExpectedPublicationBytes()) != 32 || m.AdmitBeforeMs() == nil || *m.AdmitBeforeMs() == 0 {
			return errors.New("admission requires publication and deadline")
		}
	}
	if m.Config(nil) == nil {
		return errors.New("config is required")
	}
	if err := m.Config(nil).Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return validateIdentity("expected_token", m.ExpectedTokenBytes())
}

// Validate checks the listing cursor and limit.
func (m *ListModuleConfigsRequest) Validate() error {
	return validateCursor(m.CursorBytes())
}

// Validate checks the state change request and its targets.
func (m *UpdateRealServerStateRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	if m.TargetsLength() == 0 {
		return errors.New("targets must not be empty")
	}
	keys := map[string]bool{}
	var target SetState
	for idx := range m.TargetsLength() {
		m.Targets(&target, idx)
		if err := target.Validate(); err != nil {
			return fmt.Errorf("targets[%d]: %w", idx, err)
		}
		identity := realKeyIdentity(target.Real(nil).Key(nil))
		if keys[identity] {
			return fmt.Errorf("targets[%d] duplicates an earlier key", idx)
		}
		keys[identity] = true
	}
	return validateIdentity("expected_token", m.ExpectedTokenBytes())
}

// Validate checks the weight change request and its targets.
func (m *UpdateRealServerWeightRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	if m.TargetsLength() == 0 {
		return errors.New("targets must not be empty")
	}
	keys := map[string]bool{}
	var target SetWeight
	for idx := range m.TargetsLength() {
		m.Targets(&target, idx)
		if err := target.Validate(); err != nil {
			return fmt.Errorf("targets[%d]: %w", idx, err)
		}
		identity := realKeyIdentity(target.Real(nil).Key(nil))
		if keys[identity] {
			return fmt.Errorf("targets[%d] duplicates an earlier key", idx)
		}
		keys[identity] = true
	}
	return validateIdentity("expected_token", m.ExpectedTokenBytes())
}

// Validate checks the object name and the page cursor.
func (m *GetVirtualServiceRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateCursor(m.CursorBytes())
}

// Validate checks the object name, cursor and record limit.
func (m *ListSessionsRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateCursor(m.CursorBytes())
}

// Validate checks the object name and the page cursor.
func (m *GetModuleConfigRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateCursor(m.CursorBytes())
}

// Validate checks the resize request and its requested capacity.
func (m *ResizeVirtualServiceSessionsRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	if err := validateIdentity("expected_token", m.ExpectedTokenBytes()); err != nil {
		return err
	}
	if m.NewSlots() == nil {
		return errors.New("new_slots is required")
	}
	return validateResizeSessionSlots("new_slots", *m.NewSlots())
}

// Validate checks the delete request and its expected token.
func (m *DeleteModuleConfigRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateIdentity("expected_token", m.ExpectedTokenBytes())
}

// Validate checks the status query and its cursor.
func (m *GetVirtualServiceStatusRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	if err := validateCursor(m.CursorBytes()); err != nil {
		return err
	}
	return validateOptionalIdentity("incarnation", m.IncarnationBytes())
}

// Validate checks the status query and its cursor.
func (m *GetModuleConfigStatusRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateCursor(m.CursorBytes())
}

// Validate checks the create request and its permit.
func (m *CreateServiceRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateIdentity("permit", m.PermitBytes())
}

// Validate checks the delete request and its expected token.
func (m *DeleteServiceRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateIdentity("expected_token", m.ExpectedTokenBytes())
}

// Validate checks the listing cursor and limit.
func (m *ListServicesRequest) Validate() error {
	return validateCursor(m.CursorBytes())
}

// Validate checks the object name and the page cursor.
func (m *GetServiceRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateCursor(m.CursorBytes())
}

// Validate checks the status query and its cursor.
func (m *GetServiceStatusRequest) Validate() error {
	if err := validateName("name", string(m.Name())); err != nil {
		return err
	}
	return validateCursor(m.CursorBytes())
}

// Validate checks the health context identity and its sequence.
func (m *HealthContext) Validate() error {
	if err := validateIdentity("assignment_id", m.AssignmentIdBytes()); err != nil {
		return err
	}
	if err := validateIdentity("activation_id", m.ActivationIdBytes()); err != nil {
		return err
	}
	if err := validateIdentity("stream_id", m.StreamIdBytes()); err != nil {
		return err
	}
	if err := validateIdentity("config_revision", m.ConfigRevisionBytes()); err != nil {
		return err
	}
	if m.Seq() == 0 {
		return errors.New("seq starts at 1")
	}
	return nil
}

// Validate checks the checker evidence identities and its time window.
func (m *CheckerEvidence) Validate() error {
	if m.Vs(nil) == nil {
		return errors.New("vs is required")
	}
	if err := m.Vs(nil).Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if m.Real(nil) == nil {
		return errors.New("real is required")
	}
	if err := m.Real(nil).Validate(); err != nil {
		return fmt.Errorf("real: %w", err)
	}
	if err := validateIdentity("checker_id", m.CheckerIdBytes()); err != nil {
		return err
	}
	if err := validateIdentity("probe_id", m.ProbeIdBytes()); err != nil {
		return err
	}
	if m.ProbeCompletedMs() < m.ProbeStartedMs() {
		return errors.New("probe_completed_ms precedes probe_started_ms")
	}
	return nil
}

// Validate checks the stream open request identities.
func (m *OpenHealthStreamRequest) Validate() error {
	if err := validateIdentity("assignment_id", m.AssignmentIdBytes()); err != nil {
		return err
	}
	return validateIdentity("activation_id", m.ActivationIdBytes())
}

// Validate checks the complete view submission.
func (m *SubmitHealthViewRequest) Validate() error {
	if m.Context(nil) == nil {
		return errors.New("context is required")
	}
	if err := m.Context(nil).Validate(); err != nil {
		return fmt.Errorf("context: %w", err)
	}
	var check CheckerEvidence
	for idx := range m.ChecksLength() {
		m.Checks(&check, idx)
		if err := check.Validate(); err != nil {
			return fmt.Errorf("checks[%d]: %w", idx, err)
		}
	}
	return nil
}

// Validate checks the delta submission.
func (m *SubmitHealthDeltaRequest) Validate() error {
	if m.Context(nil) == nil {
		return errors.New("context is required")
	}
	if err := m.Context(nil).Validate(); err != nil {
		return fmt.Errorf("context: %w", err)
	}
	var check CheckerEvidence
	for idx := range m.ChecksLength() {
		m.Checks(&check, idx)
		if err := check.Validate(); err != nil {
			return fmt.Errorf("checks[%d]: %w", idx, err)
		}
	}
	return nil
}

// Validate checks the heartbeat context.
func (m *HeartbeatHealthRequest) Validate() error {
	if m.Context(nil) == nil {
		return errors.New("context is required")
	}
	return m.Context(nil).Validate()
}

// Validate checks the outcome query context.
func (m *GetHealthOutcomeRequest) Validate() error {
	if m.Context(nil) == nil {
		return errors.New("context is required")
	}
	return m.Context(nil).Validate()
}

// Validate checks one chunk before assembly. Continuity and identity
// across chunks belong to the reader of a particular export.
func (m *SnapshotPage) Validate() error {
	accepted := m.Accepted(nil)
	if accepted == nil {
		return errors.New("accepted is required")
	}
	if err := accepted.Validate(); err != nil {
		return fmt.Errorf("accepted: %w", err)
	}
	if m.EncodingVersion() != SnapshotEncodingVersion {
		return fmt.Errorf("unsupported snapshot encoding version %d", m.EncodingVersion())
	}
	if m.Offset() > m.TotalBytes() || uint64(m.ChunkLength()) > m.TotalBytes()-m.Offset() {
		return errors.New("snapshot page exceeds declared size")
	}
	if m.Complete() != (uint64(m.ChunkLength()) == m.TotalBytes()-m.Offset()) ||
		m.Complete() != (m.NextCursorLength() == 0) {
		return errors.New("inconsistent snapshot completion")
	}
	if !m.Complete() && m.ChunkLength() == 0 {
		return errors.New("incomplete snapshot page makes no progress")
	}
	return validateCursor(m.NextCursorBytes())
}
