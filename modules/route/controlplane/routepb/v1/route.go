package routepb

import (
	"errors"
	"fmt"
	"strings"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
)

// MaxCounterNameLen is the longest counter name that fits in the C counter-name buffer.
const MaxCounterNameLen = 127

const nexthopCounterPrefix = "nexthop_"

func (m *DeleteConfigRequest) Validate() error {
	return commonpb.ValidateModuleName("name", m.GetName())
}

func (m *ShowFIBRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}
	if m.GetIpv4Only() && m.GetIpv6Only() {
		return errors.New("ipv4_only and ipv6_only must not both be set")
	}

	return nil
}

func (m *FIBNexthop) Validate() error {
	if m.GetSrcMac() == nil {
		return errors.New("src_mac is required")
	}
	if m.GetDstMac() == nil {
		return errors.New("dst_mac is required")
	}
	if m.GetSrcMac().GetAddr()>>48 != 0 {
		return errors.New("src_mac must be an EUI-48 address")
	}
	if m.GetDstMac().GetAddr()>>48 != 0 {
		return errors.New("dst_mac must be an EUI-48 address")
	}

	device := m.GetDevice()
	if device == "" {
		return errors.New("device is required")
	}
	if strings.IndexByte(device, 0) != -1 {
		return errors.New("device must not contain NUL")
	}
	if len(device) >= commonpb.MaxDeviceNameLen {
		return fmt.Errorf("device must be shorter than %d bytes", commonpb.MaxDeviceNameLen)
	}

	counter := m.GetCounter()
	if counter == "" {
		return nil
	}
	if !strings.HasPrefix(counter, nexthopCounterPrefix) {
		return fmt.Errorf("counter must start with %q", nexthopCounterPrefix)
	}
	if strings.IndexByte(counter, 0) != -1 {
		return errors.New("counter must not contain NUL")
	}
	if len(counter) > MaxCounterNameLen {
		return fmt.Errorf("counter must be shorter than %d bytes", MaxCounterNameLen+1)
	}

	return nil
}

func (m *FIBEntry) Validate() error {
	if m.GetRange() == nil {
		return errors.New("range is required")
	}
	if m.GetRange().GetStart() == nil {
		return errors.New("range.start is required")
	}
	if m.GetRange().GetEnd() == nil {
		return errors.New("range.end is required")
	}

	for idx, nexthop := range m.GetNexthops() {
		if err := nexthop.Validate(); err != nil {
			return fmt.Errorf("nexthops[%d]: %w", idx, err)
		}
	}

	return nil
}

func (m *FIBHost) Validate() error {
	if m.GetAddress() == nil {
		return errors.New("address is required")
	}
	if size := len(m.GetAddress().GetAddr()); size != 4 && size != 16 {
		return fmt.Errorf("address must be 4 or 16 bytes, got %d", size)
	}
	if m.GetNexthop() == nil {
		return errors.New("nexthop is required")
	}
	if err := m.GetNexthop().Validate(); err != nil {
		return fmt.Errorf("nexthop: %w", err)
	}
	// A host shares the route of an entry nexthop with the same hardware
	// identity, or gets an uncounted one: it never has a counter of its
	// own.
	if m.GetNexthop().GetCounter() != "" {
		return errors.New("nexthop.counter must be empty: hosts are not individually counted")
	}

	return nil
}

func (m *UpdateFIBRequest) Validate() error {
	if err := commonpb.ValidateModuleName("module_name", m.GetModuleName()); err != nil {
		return err
	}

	for idx, entry := range m.GetEntries() {
		if entry == nil {
			return fmt.Errorf("entries[%d] is required", idx)
		}
		if err := entry.Validate(); err != nil {
			return fmt.Errorf("entries[%d]: %w", idx, err)
		}
	}

	for idx, host := range m.GetHosts() {
		if host == nil {
			return fmt.Errorf("hosts[%d] is required", idx)
		}
		if err := host.Validate(); err != nil {
			return fmt.Errorf("hosts[%d]: %w", idx, err)
		}
	}

	return nil
}
