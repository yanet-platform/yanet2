package unrduppb

import (
	"errors"
	"fmt"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
)

const maxPort = 65535

type endpointKey struct {
	port     uint32
	protocol Protocol
}

func (m *ShowConfigRequest) Validate() error {
	return commonpb.ValidateModuleName("name", m.GetName())
}

func (m *UpdateConfigRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}
	if m.GetConfig() == nil {
		return errors.New("config is required")
	}
	if err := m.GetConfig().Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	return validateRevision(m.GetExpectedRevision(), m.GetRetire(), true)
}

func (m *DeleteConfigRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}
	return validateRevision(m.GetExpectedRevision(), m.GetRetire(), false)
}

func validIdentity(value []byte) bool {
	return len(value) == 32 && [32]byte(value) != [32]byte{}
}

func validateRevision(revision []byte, retire [][]byte, create bool) error {
	if create && len(revision) == 0 && len(retire) == 0 {
		return nil
	}
	if !validIdentity(revision) {
		return errors.New("expected_revision must be a nonzero 32-byte value")
	}
	seen := map[string]bool{}
	for _, identity := range retire {
		if !validIdentity(identity) || seen[string(identity)] {
			return errors.New("invalid or duplicate retirement")
		}
		seen[string(identity)] = true
	}
	return nil
}

func (m *Config) Validate() error {
	for idx, service := range m.GetServices() {
		if err := service.Validate(); err != nil {
			return fmt.Errorf("services[%d]: %w", idx, err)
		}
	}

	return nil
}

func (m *Service) Validate() error {
	if m.GetPeers() == nil {
		return errors.New("peers are required")
	}
	if len(m.GetEndpoints()) == 0 {
		return errors.New("endpoints must contain at least one endpoint")
	}
	seenEndpoints := map[endpointKey]struct{}{}
	for idx, endpoint := range m.GetEndpoints() {
		if err := endpoint.Validate(); err != nil {
			return fmt.Errorf("endpoints[%d]: %w", idx, err)
		}
		key := endpointKey{
			port:     endpoint.GetPort(),
			protocol: endpoint.GetProtocol(),
		}
		if _, ok := seenEndpoints[key]; ok {
			return fmt.Errorf("endpoints[%d]: endpoint %d is listed twice", idx, endpoint.GetPort())
		}
		seenEndpoints[key] = struct{}{}
	}
	if m.Locals == nil || m.Ingress == "" || m.FanoutRate == 0 || m.FanoutBurst == 0 {
		return errors.New("locals, ingress and positive rate and burst are required")
	}
	if !validIdentity(m.Incarnation) || !validIdentity(m.ModuleIncarnation) {
		return errors.New("invalid service or module incarnation")
	}

	return nil
}

func (m *Endpoint) Validate() error {
	port := m.GetPort()
	if port == 0 || port > maxPort {
		return fmt.Errorf("port %d must be in range 1..%d", port, maxPort)
	}

	switch m.GetProtocol() {
	case Protocol_PROTOCOL_TCP, Protocol_PROTOCOL_UDP:
		if !validIdentity(m.VsIncarnation) {
			return errors.New("invalid VS incarnation")
		}
		return nil
	default:
		return fmt.Errorf("protocol unknown value %d", m.GetProtocol())
	}
}
