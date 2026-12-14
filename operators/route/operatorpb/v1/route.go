package operatorpb

import (
	"errors"
	"fmt"
	"strings"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
)

// MaxMPLSLabel is the highest value of the 20-bit MPLS label field.
const MaxMPLSLabel = 1<<20 - 1

func (m *ShowRoutesRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}
	if m.GetIpv4Only() && m.GetIpv6Only() {
		return errors.New("ipv4_only and ipv6_only must not both be set")
	}

	return nil
}

func (m *LookupRouteRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}

	return nil
}

func (m *InsertRouteRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}
	if len(m.GetNexthopAddrs()) == 0 {
		return errors.New("nexthop_addrs is required")
	}
	if err := validateSourceID(m.GetSourceId()); err != nil {
		return err
	}
	if m.GetSourceId() == RouteSourceID_ROUTE_SOURCE_ID_BIRD && len(m.GetNexthopAddrs()) > 1 {
		return errors.New("nexthop_addrs must contain at most one address for non-static source")
	}

	return nil
}

func (m *DeleteRouteRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}
	if len(m.GetNexthopAddrs()) == 0 {
		return errors.New("nexthop_addrs is required")
	}
	if err := validateSourceID(m.GetSourceId()); err != nil {
		return err
	}

	return nil
}

func (m *FlushRoutesRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}

	return nil
}

func (m *CountMPLSRoutesRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}
	if m.GetIpv4Only() && m.GetIpv6Only() {
		return errors.New("ipv4_only and ipv6_only must not both be set")
	}

	return nil
}

func (m *InsertMPLSRouteRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}
	if err := validateMPLSTunnel(m.GetPrefix(), m.GetDestination(), m.GetLabel()); err != nil {
		return err
	}
	if m.GetSource() == nil {
		return errors.New("source is required")
	}
	// A zero weight takes no share of the traffic, so the rule would only
	// look published.
	if m.GetWeight() == 0 {
		return errors.New("weight must be positive")
	}

	counter := m.GetCounter()
	if strings.IndexByte(counter, 0) != -1 {
		return errors.New("counter must not contain NUL")
	}
	if len(counter) >= commonpb.MaxCounterNameLen {
		return fmt.Errorf("counter must be shorter than %d bytes", commonpb.MaxCounterNameLen)
	}

	return nil
}

func (m *LookupMPLSRouteRequest) Validate() error {
	return commonpb.ValidateModuleName("name", m.GetName())
}

func (m *DeleteMPLSRouteRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}

	return validateMPLSTunnel(m.GetPrefix(), m.GetDestination(), m.GetLabel())
}

// validateMPLSTunnel requires the prefix and destination of a manual MPLS
// rule and a label that fits the label field.
func validateMPLSTunnel(prefix *commonpb.IPPrefix, destination *commonpb.IPAddress, label uint32) error {
	if prefix == nil {
		return errors.New("prefix is required")
	}
	if destination == nil {
		return errors.New("destination is required")
	}
	if label > MaxMPLSLabel {
		return fmt.Errorf("label %d must be in range 0..%d", label, MaxMPLSLabel)
	}

	return nil
}

func (m *Update) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}

	return nil
}

func validateSourceID(sourceID RouteSourceID) error {
	if sourceID == RouteSourceID_ROUTE_SOURCE_ID_UNKNOWN {
		return errors.New("source_id is required")
	}
	if _, ok := RouteSourceID_name[int32(sourceID)]; !ok {
		return fmt.Errorf("source_id unknown value %d", sourceID)
	}

	return nil
}
