//go:build linux && (amd64 || arm64)

// Package deviceglob partitions logical device names by glob membership.
package deviceglob

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// ErrInvalidSelector marks malformed or excessively complex selectors.
var ErrInvalidSelector = errors.New("invalid device selector")

const (
	deviceWidth       = len(layout.CpModuleDevice{}.Name)
	maxSelectorStates = 8192
	maxSelectorWork   = 16 << 20
)

// DeviceClass identifies the selectors matching one logical device.
// The all-zero set is always reserved for unlisted devices.
type DeviceClass [deviceWidth]byte

// DeviceAtom accepts a set of bytes. Bit zero denotes a star because
// a device name cannot contain NUL.
type DeviceAtom [32]byte

func addByte(m *DeviceAtom, value byte) { m[value/8] |= 1 << (value % 8) }

// Accepts reports whether a single byte belongs to the atom.
func (m *DeviceAtom) Accepts(value byte) bool { return m[value/8]&(1<<(value%8)) != 0 }

// Pattern is a whole-name byte glob with adjacent stars merged.
type Pattern []DeviceAtom

// Matches retries only the last star, consuming one more byte each time.
func (m Pattern) Matches(name []byte) bool {
	token, offset, star, retry := 0, 0, -1, 0
	for offset < len(name) {
		switch {
		case token < len(m) && m[token].Accepts(0):
			star, retry = token, offset
			token++
		case token < len(m) && m[token].Accepts(name[offset]):
			token++
			offset++
		case star >= 0:
			retry++
			offset, token = retry, star+1
		default:
			return false
		}
	}
	for token < len(m) && m[token].Accepts(0) {
		token++
	}
	return token == len(m)
}

func devicePattern(pattern string) (Pattern, error) {
	if pattern == "" || len(pattern) >= deviceWidth || strings.IndexByte(pattern, 0) >= 0 {
		return nil, fmt.Errorf("invalid device selector %q: %w", pattern, ErrInvalidSelector)
	}
	var atoms []DeviceAtom
	for len(pattern) > 0 {
		var atom DeviceAtom
		value := pattern[0]
		pattern = pattern[1:]
		switch value {
		case '*':
			if len(atoms) > 0 && atoms[len(atoms)-1].Accepts(0) {
				continue
			}
			addByte(&atom, 0)
		case '?':
			for idx := range atom {
				atom[idx] = 255
			}
			atom[0] &^= 1
		case '[':
			inverted := len(pattern) > 0 && (pattern[0] == '!' || pattern[0] == '^')
			if inverted {
				pattern = pattern[1:]
			}
			for len(pattern) > 0 && pattern[0] != ']' {
				first, rest, err := literal(pattern)
				if err != nil {
					return nil, err
				}
				last := first
				pattern = rest
				if len(pattern) > 1 && pattern[0] == '-' && pattern[1] != ']' {
					last, pattern, err = literal(pattern[1:])
					if err != nil {
						return nil, err
					}
					if last < first {
						return nil, fmt.Errorf("descending byte range: %w", ErrInvalidSelector)
					}
				}
				for idx := int(first); idx <= int(last); idx++ {
					addByte(&atom, byte(idx))
				}
			}
			if len(pattern) == 0 || atom == (DeviceAtom{}) {
				return nil, fmt.Errorf("empty or unterminated byte class: %w", ErrInvalidSelector)
			}
			pattern = pattern[1:]
			if inverted {
				for idx := range atom {
					atom[idx] = ^atom[idx]
				}
				atom[0] &^= 1
			}
		case '\\':
			if len(pattern) == 0 {
				return nil, fmt.Errorf("dangling escape: %w", ErrInvalidSelector)
			}
			addByte(&atom, pattern[0])
			pattern = pattern[1:]
		default:
			addByte(&atom, value)
		}
		atoms = append(atoms, atom)
	}
	return atoms, nil
}

func literal(pattern string) (byte, string, error) {
	if pattern[0] == '\\' {
		pattern = pattern[1:]
		if len(pattern) == 0 {
			return 0, "", fmt.Errorf("dangling escape: %w", ErrInvalidSelector)
		}
	}
	return pattern[0], pattern[1:], nil
}

// DeviceSelectors retains glob predicates, reachable sets and the fallback.
// Classes are indexed by the module device ID used by CompileDevice.
type DeviceSelectors struct {
	Patterns []Pattern
	Classes  []DeviceClass
}

// IDs expands a selector to all matching device IDs.
func (m *DeviceSelectors) IDs(index int) []uint32 {
	if index < 0 || index >= len(m.Patterns) {
		return nil
	}
	var ids []uint32
	for idx, set := range m.Classes {
		if set[index/8]&(1<<(index%8)) != 0 {
			ids = append(ids, uint32(idx))
		}
	}
	return ids
}

// CompileDeviceSelectors discovers every reachable combination of matches
// by breadth-first subset construction up to the device name length limit.
func CompileDeviceSelectors(names []string) (*DeviceSelectors, error) {
	if len(names) > deviceWidth*8 {
		return nil, fmt.Errorf("too many device selectors: %w", ErrInvalidSelector)
	}
	result := &DeviceSelectors{Classes: []DeviceClass{{}}}
	// At most 640 patterns of 79 atoms and one accepting position each
	// fit in the uint16 indices of a DFA state.
	var positions []position
	var initial []uint16
	alphabet := []DeviceAtom{{}}
	for value := 1; value < 256; value++ {
		addByte(&alphabet[0], byte(value))
	}
	for idx, name := range names {
		pattern, err := devicePattern(name)
		if err != nil {
			return nil, fmt.Errorf("device selector %q: %w", name, err)
		}
		result.Patterns = append(result.Patterns, pattern)
		initial = append(initial, uint16(len(positions)))
		for _, atom := range pattern {
			positions = append(positions, position{Atom: atom, Accept: -1})
			if atom.Accepts(0) {
				continue
			}
			// Bytes with identical membership induce the same transitions.
			for group, values := range alphabet {
				var inside, outside DeviceAtom
				for part, bits := range values {
					inside[part] = bits & atom[part]
					outside[part] = bits &^ atom[part]
				}
				if inside != (DeviceAtom{}) && outside != (DeviceAtom{}) {
					alphabet[group] = inside
					alphabet = append(alphabet, outside)
				}
			}
		}
		positions = append(positions, position{Accept: idx})
	}
	var representatives []byte
	for _, group := range alphabet {
		for value := 1; value < 256; value++ {
			if group.Accepts(byte(value)) {
				representatives = append(representatives, byte(value))
				break
			}
		}
	}
	if err := discover(result, positions, initial, representatives); err != nil {
		return nil, err
	}
	return result, nil
}

type position struct {
	Atom   DeviceAtom
	Accept int
}

// A star can consume a byte or advance without input. Consecutive stars
// have already been merged, so one step closes every epsilon edge.
func closure(state []uint16, positions []position) []uint16 {
	var closed []uint16
	for _, index := range state {
		if len(closed) > 0 && closed[len(closed)-1] >= index {
			continue
		}
		closed = append(closed, index)
		if positions[index].Atom.Accepts(0) {
			closed = append(closed, index+1)
		}
	}
	return closed
}

func stateKey(active []uint16) string {
	key := make([]byte, 0, len(active)*2)
	for _, index := range active {
		key = append(key, byte(index), byte(index>>8))
	}
	return string(key)
}

func discover(m *DeviceSelectors, positions []position, initial []uint16, alphabet []byte) error {
	type state struct {
		Active []uint16
		Depth  int
	}
	queue := []state{{closure(initial, positions), 0}}
	seen := map[string]bool{stateKey(queue[0].Active): true}
	classes := map[DeviceClass]bool{{}: true}
	work := 0
	for head := 0; head < len(queue); head++ {
		current := queue[head]
		var set DeviceClass
		for _, index := range current.Active {
			if selector := positions[index].Accept; selector >= 0 {
				set[selector/8] |= 1 << (selector % 8)
			}
		}
		if !classes[set] {
			classes[set] = true
			m.Classes = append(m.Classes, set)
		}
		if current.Depth == deviceWidth-1 {
			continue
		}
		work += len(current.Active) * len(alphabet)
		if work > maxSelectorWork {
			return fmt.Errorf("device selector work limit: %w", ErrInvalidSelector)
		}
		for _, value := range alphabet {
			var next []uint16
			for _, index := range current.Active {
				atom := &positions[index].Atom
				if atom.Accepts(0) {
					next = append(next, index)
				} else if atom.Accepts(value) {
					next = append(next, index+1)
				}
			}
			if len(next) == 0 {
				continue
			}
			next = closure(next, positions)
			key := stateKey(next)
			if seen[key] {
				continue
			}
			if len(queue) >= maxSelectorStates {
				return fmt.Errorf("device selector state limit: %w", ErrInvalidSelector)
			}
			seen[key] = true
			queue = append(queue, state{next, current.Depth + 1})
		}
	}
	slices.SortFunc(m.Classes, func(left, right DeviceClass) int { return slices.Compare(left[:], right[:]) })
	return nil
}
