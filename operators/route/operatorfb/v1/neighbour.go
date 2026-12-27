package operatorfb

import (
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
)

func (m *NeighbourEntry) Validate() error {
	var hardware, link commonfb.MACAddress
	if m == nil || m.HardwareAddr(&hardware) == nil {
		return errors.New("hardware_addr is required")
	}
	if m.LinkAddr(&link) == nil {
		return errors.New("link_addr is required")
	}
	if _, ok := xnetip.MacAddrFromUint64(hardware.Addr()); !ok {
		return errors.New("hardware_addr must be an EUI-48 address")
	}
	if _, ok := xnetip.MacAddrFromUint64(link.Addr()); !ok {
		return errors.New("link_addr must be an EUI-48 address")
	}
	return commonfb.ValidateTargetName("device", m.Device(), commonfb.MaxDeviceNameLen)
}

func (m *CreateNeighbourTableRequest) Validate() error {
	if m == nil || len(m.Name()) == 0 {
		return errors.New("name is required")
	}
	// The stored name also reaches clients that require UTF-8 on reads.
	if !utf8.Valid(m.Name()) {
		return errors.New("name must be valid UTF-8")
	}
	return nil
}

func validateEntries(count int, at func(*NeighbourEntry, int) bool) error {
	var entry NeighbourEntry
	for idx := range count {
		at(&entry, idx)
		if err := entry.Validate(); err != nil {
			return fmt.Errorf("entries[%d]: %w", idx, err)
		}
	}
	return nil
}

func (m *UpdateNeighboursRequest) Validate() error {
	if m == nil {
		return nil
	}
	return validateEntries(m.EntriesLength(), m.Entries)
}

// Validate requires an explicit table even when clearing all entries.
func (m *SwapNeighboursRequest) Validate() error {
	if m == nil || len(m.TableName()) == 0 {
		return errors.New("table_name is required")
	}
	return validateEntries(m.EntriesLength(), m.Entries)
}
