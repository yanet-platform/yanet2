package operatorpb

import (
	"errors"
	"fmt"
	"time"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
)

func (m *NeighbourEntry) Validate() error {
	if m.GetHardwareAddr() == nil {
		return errors.New("hardware_addr is required")
	}
	if m.GetLinkAddr() == nil {
		return errors.New("link_addr is required")
	}
	if m.GetHardwareAddr().GetAddr()>>48 != 0 {
		return errors.New("hardware_addr must be an EUI-48 address")
	}
	if m.GetLinkAddr().GetAddr()>>48 != 0 {
		return errors.New("link_addr must be an EUI-48 address")
	}
	if m.GetIfindex() < 0 {
		return errors.New("ifindex must not be negative")
	}

	return commonpb.ValidateDeviceName("device", m.GetDevice())
}

func (m *CreateNeighbourTableRequest) Validate() error {
	if m.GetName() == "" {
		return errors.New("name is required")
	}

	return nil
}

func (m *UpdateNeighboursRequest) Validate() error {
	for idx, entry := range m.GetEntries() {
		if err := entry.Validate(); err != nil {
			return fmt.Errorf("entries[%d]: %w", idx, err)
		}
	}

	return nil
}

// Validate requires an explicit table, complete neighbour entries and positive
// link indices with valid logical device names.
func (m *SwapNeighboursRequest) Validate() error {
	if m.GetTable() == "" {
		return errors.New("table is required")
	}
	for idx, entry := range m.GetEntries() {
		if err := entry.Validate(); err != nil {
			return fmt.Errorf("entries[%d]: %w", idx, err)
		}
	}
	for index, device := range m.GetLinks() {
		if index <= 0 {
			return fmt.Errorf("links[%d]: index must be positive", index)
		}
		if err := commonpb.ValidateDeviceName("device", device); err != nil {
			return fmt.Errorf("links[%d]: %w", index, err)
		}
	}
	return nil
}

// ToNeighbourEntries converts a validated snapshot, rejecting malformed next hops.
//
// An invalid entry rejects the entire observation. Repeated IP/device pairs
// retain the last entry in the request.
func (m *SwapNeighboursRequest) ToNeighbourEntries() (map[neigh.Key]neigh.NeighbourEntry, error) {
	entries := make(map[neigh.Key]neigh.NeighbourEntry, len(m.GetEntries()))
	for _, entry := range m.GetEntries() {
		address, err := entry.GetNextHop().ToAddr()
		if err != nil {
			return nil, fmt.Errorf("invalid next hop: %w", err)
		}
		key, err := neigh.NewKey(address, entry.GetDevice())
		if err != nil {
			return nil, err
		}
		entries[key] = neigh.NeighbourEntry{
			NextHop: key.Address,
			Ifindex: int(entry.GetIfindex()),
			HardwareRoute: neigh.HardwareRoute{
				SourceMAC:      entry.GetHardwareAddr().EUI48(),
				DestinationMAC: entry.GetLinkAddr().EUI48(),
				Device:         entry.GetDevice(),
			},
			UpdatedAt: time.Unix(entry.GetUpdatedAt(), 0),
			State:     neigh.NeighbourState(entry.GetState()),
			Priority:  entry.GetPriority(),
		}
	}
	return entries, nil
}

// Validate checks the optional exact device used for neighbour removal.
func (m *RemoveNeighboursRequest) Validate() error {
	if m.GetDevice() == "" {
		return nil
	}
	return commonpb.ValidateDeviceName("device", m.GetDevice())
}
