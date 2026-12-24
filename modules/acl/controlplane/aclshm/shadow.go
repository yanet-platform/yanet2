//go:build linux && (amd64 || arm64)

package aclshm

import (
	"encoding/binary"
	"net/netip"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
)

// A network covers another when all bits it fixes are also fixed to
// the same values there. IPv6 can have independent prefixes in both halves.
type addressBits struct{ High, Low uint64 }

// Masked keeps only the fixed bits of a network.
func (m addressBits) Masked(mask addressBits) addressBits {
	return addressBits{m.High & mask.High, m.Low & mask.Low}
}

func network4(prefix netip.Prefix) (addressBits, addressBits) {
	address := prefix.Addr().As4()
	return addressBits{Low: uint64(binary.BigEndian.Uint32(address[:]))}, addressBits{Low: uint64(^uint32(0) << (32 - prefix.Bits()))}
}

func network6(network classify.Net6Network) (addressBits, addressBits) {
	return addressBits{binary.BigEndian.Uint64(network.Addr[:8]), binary.BigEndian.Uint64(network.Addr[8:])},
		addressBits{binary.BigEndian.Uint64(network.Mask[:8]), binary.BigEndian.Uint64(network.Mask[8:])}
}

// Each mask indexes the earlier unrestricted rules that contain a prefix.
type shadowBucket struct {
	Mask  addressBits
	Heads map[addressBits]int
	Links []shadowLink
}

// One-based links keep a missing prefix at the end of the list.
type shadowLink struct{ Rule, Next int }

type shadowIndex []shadowBucket

// Add records one network of a potential covering rule.
func (m *shadowIndex) Add(address, mask addressBits, number int) {
	key := address.Masked(mask)
	for idx := range *m {
		bucket := &(*m)[idx]
		if bucket.Mask == mask {
			bucket.Links = append(bucket.Links, shadowLink{Rule: number, Next: bucket.Heads[key]})
			bucket.Heads[key] = len(bucket.Links)
			return
		}
	}
	*m = append(*m, shadowBucket{Mask: mask, Heads: map[addressBits]int{key: 1}, Links: []shadowLink{{Rule: number}}})
}

// A candidate advances one step per network it covers. Only a single
// earlier rule covering every network on both sides can reach the end.
type shadowSearch struct {
	rules    []rule
	Progress []int
	step     int
	Budget   int
}

// Advance reports whether any candidate still covers the rule so far.
func (m *shadowSearch) Advance(index shadowIndex, address, mask addressBits, devices []uint32, first bool) bool {
	m.step++
	found := false
	for _, bucket := range index {
		parent := bucket.Mask
		if mask.Masked(parent) != parent {
			continue
		}
		for head := bucket.Heads[address.Masked(parent)]; head != 0; {
			m.Budget--
			if m.Budget < 0 {
				return false
			}
			link := bucket.Links[head-1]
			head = link.Next
			idx := link.Rule
			if first {
				earlier := m.rules[idx].Devices
				if !coversDevices(earlier, devices) {
					continue
				}
			} else if m.Progress[idx] != m.step-1 {
				continue
			}
			m.Progress[idx] = m.step
			found = true
		}
	}
	return found
}

func coversDevices(earlier, devices []uint32) bool {
	if len(earlier) == 0 {
		return true
	}
	if len(devices) == 0 {
		return false
	}
	for _, device := range devices {
		if !slices.Contains(earlier, device) {
			return false
		}
	}
	return true
}

// The caller may stop at the first failed intersection. A new search
// starts with device coverage and ignores all previous progress.
func coveredByEarlier[Network any](
	search *shadowSearch, indexes [2]shadowIndex, networks [2][]Network,
	devices []uint32, bits func(Network) (addressBits, addressBits),
) bool {
	// Bound scans of overlapping prefixes. Exhausting the budget
	// leaves the rule in the classifier.
	const candidatesPerNetwork = 64
	search.Budget = candidatesPerNetwork * (len(networks[0]) + len(networks[1]))
	for side, list := range networks {
		for pos, network := range list {
			address, mask := bits(network)
			if !search.Advance(indexes[side], address, mask, devices, side == 0 && pos == 0) {
				return false
			}
		}
	}
	return true
}

// pruneShadowed changes only family membership. Rule numbers, linked
// devices and counter assignments remain those of the original ruleset.
//
// Index only plain rules that match every protocol and fragment. Each
// later rule must be covered by one of them on both address axes.
func pruneShadowed[Network any](
	rules []rule, family *projection, sides func(*rule) ([]Network, []Network),
	bits func(Network) (addressBits, addressBits),
) {
	var search shadowSearch
	var indexes [2]shadowIndex
	for idx := range rules {
		if !family.Members[idx] {
			continue
		}
		item := &rules[idx]
		destinations, sources := sides(item)
		networks := [2][]Network{destinations, sources}
		if search.Progress != nil && coveredByEarlier(&search, indexes, networks, item.Devices, bits) {
			family.Members[idx] = false
			family.Count--
			continue
		}
		if item.Fragment != classify.FragmentAny || len(item.PlainIPProto) != 1 ||
			item.PlainIPProto[0] != (classify.LineRange{To: plainDomain - 1}) {
			continue
		}
		if search.Progress == nil {
			search = shadowSearch{rules: rules, Progress: make([]int, len(rules))}
		}
		for side, list := range networks {
			for _, network := range list {
				address, mask := bits(network)
				indexes[side].Add(address, mask, idx)
			}
		}
	}
}
