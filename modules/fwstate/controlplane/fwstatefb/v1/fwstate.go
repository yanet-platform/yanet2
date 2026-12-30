package fwstatefb

import (
	"errors"
	"fmt"
	"time"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	fwstatemapfb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapfb/v1"
)

const (
	// TTL48Max is the largest timeout value storable in the 48-bit field.
	TTL48Max uint64 = (1 << 48) - 1

	// maxSyncPort is the highest value accepted for a sync port,
	// matching the width of the C-side uint16 port fields.
	maxSyncPort uint32 = 65535

	// ipv6HeaderLen and udpHeaderLen are the wire headers the sync MTU
	// counts in front of the frames.
	ipv6HeaderLen uint32 = 40
	udpHeaderLen  uint32 = 8

	// syncFrameLen is the wire size of one sync frame.
	syncFrameLen uint32 = 56

	// MinSyncMTU is the smallest nonzero sync MTU: the IPv6 and UDP
	// headers plus one frame. It mirrors the C FWSTATE_SYNC_MIN_MTU.
	MinSyncMTU = ipv6HeaderLen + udpHeaderLen + syncFrameLen

	// maxSyncMTU matches the width of the C-side uint16 sync_mtu field.
	maxSyncMTU uint32 = 65535

	// defaultTCPTimeout is the timeout of every TCP state in a new config.
	// It mirrors the C FW_STATE_DEFAULT_TIMEOUT.
	defaultTCPTimeout = uint64(120 * time.Second)

	// defaultUDPTimeout and defaultTimeout are the UDP and fallback
	// timeouts of a new config.
	defaultUDPTimeout = uint64(30 * time.Second)
	defaultTimeout    = uint64(16 * time.Second)

	// defaultSyncMTU is the sync MTU of a new config, which a zero sync MTU
	// also selects. It mirrors the C FWSTATE_SYNC_DEFAULT_MTU.
	defaultSyncMTU uint32 = 1500
)

// DefaultSyncConfig returns the sync settings a new module config starts
// with.
//
// It names no endpoint and carries the production timeouts and sync MTU,
// with every scalar present, as the module reports a fresh config. The
// values mirror the defaults the C module installs, so a consumer can build
// a complete config on them without the native bindings.
func DefaultSyncConfig() *SyncConfigT {
	return &SyncConfigT{
		TcpSynAck:           new(defaultTCPTimeout),
		TcpSyn:              new(defaultTCPTimeout),
		TcpFin:              new(defaultTCPTimeout),
		Tcp:                 new(defaultTCPTimeout),
		Udp:                 new(defaultUDPTimeout),
		Default:             new(defaultTimeout),
		SyncSuppressTimeout: new(uint64(0)),
		SyncMtu:             new(defaultSyncMTU),
	}
}

// Validate checks the target and links. The service validates sync
// settings once, after filling in missing values from the stored config.
func (m *UpdateConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen); err != nil {
		return err
	}
	if name := m.MapNameV4(); len(name) != 0 {
		if err := fwstatemapfb.ValidateMapNameField("map_name_v4", name); err != nil {
			return err
		}
	}
	if name := m.MapNameV6(); len(name) != 0 {
		if err := fwstatemapfb.ValidateMapNameField("map_name_v6", name); err != nil {
			return err
		}
	}
	return nil
}

func (m *ShowConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}

func (m *DeleteConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}

// ValidateSnapshot rejects partial updates. Replay must replace every
// previous setting on the target, including both map links.
func (m *UpdateConfigRequest) ValidateSnapshot() error {
	if err := m.Validate(); err != nil {
		return err
	}
	if m.MapNameV4() == nil || m.MapNameV6() == nil {
		return errors.New("incomplete fwstate map links")
	}
	return m.SyncConfig(nil).ValidateTarget(m.Receive())
}

// ValidateTarget checks the complete policy for one pipeline module.
func (m *SyncConfig) ValidateTarget(receive bool) error {
	if err := m.ValidateMerged(); err != nil {
		return err
	}
	if receive && m.EndpointsLength() != 0 {
		return errors.New("fwstate-receive cannot emit sync packets")
	}
	if !receive && m.ListenersLength() != 0 {
		return errors.New("listeners require fwstate-receive")
	}
	return nil
}

// ValidateMerged checks the complete settings before shared memory is
// allocated. A replay snapshot must carry the same fields as a merge.
func (m *SyncConfig) ValidateMerged() error {
	if m == nil || m.SyncMtu() == nil || m.SyncSuppressTimeout() == nil {
		return errors.New("incomplete fwstate sync settings")
	}
	if err := validateSyncMTU(*m.SyncMtu()); err != nil {
		return err
	}
	suppress := *m.SyncSuppressTimeout()
	if suppress > TTL48Max {
		return fmt.Errorf("sync_suppress_timeout %d exceeds maximum allowed value %d", suppress, TTL48Max)
	}
	var invalid []string
	for _, timeout := range [...]struct {
		Name  string
		Value *uint64
	}{
		{"tcp_syn_ack", m.TcpSynAck()},
		{"tcp_syn", m.TcpSyn()},
		{"tcp_fin", m.TcpFin()},
		{"tcp", m.Tcp()},
		{"udp", m.Udp()},
		{"default", m.Default()},
	} {
		if timeout.Value == nil {
			return fmt.Errorf("missing timeout %s", timeout.Name)
		}
		// Subtraction avoids wraparound for large timeouts.
		if *timeout.Value > TTL48Max-suppress {
			invalid = append(invalid, timeout.Name+"+sync_suppress_timeout")
		}
	}
	if len(invalid) != 0 {
		return fmt.Errorf("timeout values exceed 48-bit limit: %v", invalid)
	}
	return m.validateEndpoints()
}

func (m *SyncConfig) validateEndpoints() error {
	if count := m.EndpointTargetsLength(); count != 0 && count != m.EndpointsLength() {
		return errors.New("endpoint_targets must be empty or have one entry per endpoint")
	}
	var target SyncTarget
	for idx := range m.EndpointTargetsLength() {
		m.EndpointTargets(&target, idx)
		switch target.Mode() {
		case SyncModePIPELINE:
			if len(target.Device()) != 0 {
				return fmt.Errorf("endpoint_targets[%d]: PIPELINE takes no device", idx)
			}
		case SyncModeIN, SyncModeOUT:
			if err := commonfb.ValidateTargetName("device", target.Device(), commonfb.MaxDeviceNameLen); err != nil {
				return fmt.Errorf("endpoint_targets[%d]: %w", idx, err)
			}
		default:
			return fmt.Errorf("endpoint_targets[%d]: unknown mode %d", idx, target.Mode())
		}
	}
	var endpoint SyncEndpoint
	var listener SyncListenEndpoint
	var address commonfb.IPv6Address
	for idx := range m.EndpointsLength() {
		m.Endpoints(&endpoint, idx)
		if err := validateAddress(endpoint.SrcAddr(&address)); err != nil {
			return fmt.Errorf("endpoints[%d].src_addr %w", idx, err)
		}
		if address.ToAddr().IsMulticast() {
			return fmt.Errorf("endpoints[%d].src_addr must not be a multicast address", idx)
		}
		if err := validateAddress(endpoint.DstAddr(&address)); err != nil {
			return fmt.Errorf("endpoints[%d].dst_addr %w", idx, err)
		}
		if port := endpoint.Port(); port == 0 || port > maxSyncPort {
			return fmt.Errorf("endpoints[%d].port must be in 1..%d, got %d", idx, maxSyncPort, port)
		}
	}
	for idx := range m.ListenersLength() {
		m.Listeners(&listener, idx)
		if err := validateAddress(listener.DstAddr(&address)); err != nil {
			return fmt.Errorf("listeners[%d].dst_addr %w", idx, err)
		}
		if port := listener.Port(); port == 0 || port > maxSyncPort {
			return fmt.Errorf("listeners[%d].port must be in 1..%d, got %d", idx, maxSyncPort, port)
		}
	}
	return nil
}

func validateAddress(address *commonfb.IPv6Address) error {
	parsed := address.ToAddr()
	if parsed.Is4In6() {
		return errors.New("must not be an IPv4-mapped IPv6 address")
	}
	if parsed.IsUnspecified() {
		return errors.New("must not be an unspecified address")
	}
	return nil
}

func validateSyncMTU(mtu uint32) error {
	if mtu == 0 {
		return nil
	}
	if mtu < MinSyncMTU {
		return fmt.Errorf("sync_mtu %d is below the minimum %d", mtu, MinSyncMTU)
	}
	if mtu > maxSyncMTU {
		return fmt.Errorf("sync_mtu %d exceeds maximum allowed value %d", mtu, maxSyncMTU)
	}
	return nil
}
