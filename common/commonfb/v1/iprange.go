package commonfb

import (
	"errors"
	"fmt"
	"net/netip"

	flatbuffers "github.com/google/flatbuffers/go"
)

// PutIPRange writes an inclusive range, preserving both address families.
func PutIPRange(builder *flatbuffers.Builder, start, end netip.Addr) (flatbuffers.UOffsetT, error) {
	if err := checkRange(start, end); err != nil {
		return 0, err
	}
	first := PutIPAddress(builder, start)
	last := PutIPAddress(builder, end)
	IPRangeStart(builder)
	IPRangeAddStart(builder, first)
	IPRangeAddEnd(builder, last)
	return IPRangeEnd(builder), nil
}

func checkRange(start, end netip.Addr) error {
	switch {
	case !start.IsValid() || !end.IsValid():
		return errors.New("invalid range endpoint")
	case start.Is4() != end.Is4():
		return errors.New("address family mismatch")
	case start.Compare(end) > 0:
		return fmt.Errorf("start %s is after end %s", start, end)
	}
	return nil
}

// ToRange checks the endpoints before returning them in wire order.
func (m *IPRange) ToRange() (netip.Addr, netip.Addr, error) {
	var address IPAddress
	if m == nil || m.Start(&address) == nil {
		return netip.Addr{}, netip.Addr{}, errors.New("start is required")
	}
	start, err := address.ToAddr()
	if err != nil {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("start: %w", err)
	}
	if m.End(&address) == nil {
		return netip.Addr{}, netip.Addr{}, errors.New("end is required")
	}
	end, err := address.ToAddr()
	if err != nil {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("end: %w", err)
	}
	return start, end, checkRange(start, end)
}
