package operatorfb

import (
	"errors"
	"fmt"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
)

func validateRouteName(name []byte) error {
	return commonfb.ValidateTargetName("name", name, commonfb.MaxModuleNameLen)
}

func validateRouteFilter(name []byte, ipv4Only, ipv6Only bool) error {
	if err := validateRouteName(name); err != nil {
		return err
	}
	if ipv4Only && ipv6Only {
		return errors.New("ipv4_only and ipv6_only must not both be set")
	}
	return nil
}

func (m *ShowRoutesRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return validateRouteFilter(m.Name(), m.Ipv4Only(), m.Ipv6Only())
}

func (m *CountMPLSRoutesRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return validateRouteFilter(m.Name(), m.Ipv4Only(), m.Ipv6Only())
}

func (m *LookupRouteRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return validateRouteName(m.Name())
}

func (m *LookupMPLSRouteRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return validateRouteName(m.Name())
}

func validateMutation(name []byte, nexthops int, source RouteSourceID) error {
	if err := validateRouteName(name); err != nil {
		return err
	}
	if nexthops == 0 {
		return errors.New("nexthop_addrs is required")
	}
	switch source {
	case RouteSourceIDROUTE_SOURCE_ID_UNKNOWN:
		return errors.New("source_id is required")
	case RouteSourceIDROUTE_SOURCE_ID_STATIC, RouteSourceIDROUTE_SOURCE_ID_BIRD:
		return nil
	default:
		return fmt.Errorf("source_id unknown value %d", source)
	}
}

func (m *InsertRouteRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := validateMutation(m.Name(), m.NexthopAddrsLength(), m.SourceId()); err != nil {
		return err
	}
	if m.SourceId() == RouteSourceIDROUTE_SOURCE_ID_BIRD && m.NexthopAddrsLength() > 1 {
		return errors.New("nexthop_addrs must contain at most one address for non-static source")
	}
	return nil
}

func (m *DeleteRouteRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return validateMutation(m.Name(), m.NexthopAddrsLength(), m.SourceId())
}

func (m *FlushRoutesRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return validateRouteName(m.Name())
}

func (m *FeedRIBRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := validateRouteName(m.Name()); err != nil {
		return err
	}
	var communities, labels uint64
	var update Update
	for idx := range m.UpdatesLength() {
		m.Updates(&update, idx)
		communities += uint64(update.LargeCommunityCount())
		labels += uint64(update.MplsLabelCount())
	}
	if communities != uint64(m.LargeCommunitiesLength()) {
		return fmt.Errorf("large_communities: expected %d entries, got %d", communities, m.LargeCommunitiesLength())
	}
	if labels != uint64(m.MplsLabelStackLength()) {
		return fmt.Errorf("mpls_label_stack: expected %d entries, got %d", labels, m.MplsLabelStackLength())
	}
	return nil
}
