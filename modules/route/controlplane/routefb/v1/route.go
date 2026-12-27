package routefb

import (
	"bytes"
	"errors"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// NexthopCounterPrefix keeps names distinct from built-in counters.
const NexthopCounterPrefix = "nexthop_"

func NewShowFIBRequest(name string) *xgrpc.FlatBuffer[ShowFIBRequest] {
	builder := flatbuffers.NewBuilder(len(name))
	builder.Finish((&ShowFIBRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowFIBRequest](builder)
}

func (m *DeleteConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}

func (m *ShowFIBRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen); err != nil {
		return err
	}
	if m.Ipv4Only() && m.Ipv6Only() {
		return errors.New("ipv4_only and ipv6_only must not both be set")
	}
	return nil
}

func (m *FIBNexthop) Validate() error {
	var source, destination commonfb.MACAddress
	if m == nil || m.SrcMac(&source) == nil {
		return errors.New("src_mac is required")
	}
	if m.DstMac(&destination) == nil {
		return errors.New("dst_mac is required")
	}
	if _, ok := xnetip.MacAddrFromUint64(source.Addr()); !ok {
		return errors.New("src_mac must be an EUI-48 address")
	}
	if _, ok := xnetip.MacAddrFromUint64(destination.Addr()); !ok {
		return errors.New("dst_mac must be an EUI-48 address")
	}
	if err := commonfb.ValidateTargetName("device", m.Device(), commonfb.MaxDeviceNameLen); err != nil {
		return err
	}
	counter := m.Counter()
	if len(counter) == 0 {
		return nil
	}
	if !bytes.HasPrefix(counter, []byte(NexthopCounterPrefix)) {
		return fmt.Errorf("counter must start with %q", NexthopCounterPrefix)
	}
	return commonfb.ValidateTargetName("counter", counter, commonfb.MaxCounterNameLen)
}

func (m *FIBEntry) Validate() error {
	var bounds commonfb.IPRange
	if m == nil || m.Range(&bounds) == nil {
		return errors.New("range is required")
	}
	if _, _, err := bounds.ToRange(); err != nil {
		return fmt.Errorf("range.%w", err)
	}
	var nexthop FIBNexthop
	for idx := range m.NexthopsLength() {
		m.Nexthops(&nexthop, idx)
		if err := nexthop.Validate(); err != nil {
			return fmt.Errorf("nexthops[%d]: %w", idx, err)
		}
	}
	return nil
}

func (m *FIBHost) Validate() error {
	var address commonfb.IPAddress
	if m.Address(&address) == nil {
		return errors.New("address is required")
	}
	if _, err := address.ToAddr(); err != nil {
		return fmt.Errorf("address: %w", err)
	}
	var nexthop FIBNexthop
	if m.Nexthop(&nexthop) == nil {
		return errors.New("nexthop is required")
	}
	if err := nexthop.Validate(); err != nil {
		return fmt.Errorf("nexthop: %w", err)
	}
	if len(nexthop.Counter()) != 0 {
		return errors.New("nexthop.counter must be empty: hosts are not individually counted")
	}
	return nil
}

func (m *UpdateFIBRequest) Validate() error {
	if m == nil {
		return errors.New("module_name is required")
	}
	if err := commonfb.ValidateTargetName("module_name", m.ModuleName(), commonfb.MaxModuleNameLen); err != nil {
		return err
	}
	var entry FIBEntry
	for idx := range m.EntriesLength() {
		m.Entries(&entry, idx)
		if err := entry.Validate(); err != nil {
			return fmt.Errorf("entries[%d]: %w", idx, err)
		}
	}
	var host FIBHost
	for idx := range m.HostsLength() {
		m.Hosts(&host, idx)
		if err := host.Validate(); err != nil {
			return fmt.Errorf("hosts[%d]: %w", idx, err)
		}
	}
	return nil
}
