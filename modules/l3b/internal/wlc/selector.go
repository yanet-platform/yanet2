package wlc

import (
	"errors"
	"hash/crc32"
	"math"
	"math/bits"
	"runtime"
	"slices"

	"golang.org/x/sync/errgroup"
)

const (
	CellsPerReal = 1600
	MaxBindings  = 2097151
	sideLength   = 8096
	invalid      = math.MaxUint32
)

// Selector keeps the canonical head order independent of the current indices
// in the dataplane. A candidate shares only immutable geometry with its parent.
type Selector struct {
	keys               []string
	heads              [][]uint32
	requested, enabled []uint32
	active             []uint64
	lookup, counts     []uint32
	invalidCells       uint32
}

// The pinned builder seeds MT19937 with a single word, not a byte string.
type generator struct {
	words    [624]uint32
	position int
}

func (m *generator) next() uint32 {
	if m.position == len(m.words) {
		for idx, word := range m.words[:] {
			mixed := word&0x80000000 | m.words[(idx+1)%624]&0x7fffffff
			m.words[idx] = m.words[(idx+397)%624] ^ mixed>>1 ^ (mixed&1)*0x9908b0df
		}
		m.position = 0
	}
	word := m.words[m.position]
	m.position++
	word ^= word >> 11
	word ^= (word << 7) & 0x9d2c5680
	word ^= (word << 15) & 0xefc60000
	return word ^ (word >> 18)
}

func sideRing(keys []string, salt uint32) []uint32 {
	ring := make([]uint32, sideLength)
	// An exclusive endpoint at zero has no interval. If all endpoints are
	// zero, the default owner (the first canonical key) fills the ring.
	for idx, key := range keys {
		end := crc32.Update(salt, crc32.IEEETable, []byte(key)) % sideLength
		if end != 0 && ring[end] == 0 {
			ring[end] = uint32(idx) + 1
		}
	}
	start := 0
	for end, owner := range ring {
		if owner == 0 {
			continue
		}
		for start < end {
			ring[start] = owner - 1
			start++
		}
	}
	for ; start < len(ring); start++ {
		ring[start] = ring[0]
	}
	return ring
}

func makeHeads(keys []string) [][]uint32 {
	if len(keys) == 0 {
		return nil
	}
	random := generator{position: 624}
	random.words[0] = 42
	for idx := 1; idx < len(random.words); idx++ {
		previous := random.words[idx-1]
		random.words[idx] = 1812433253*(previous^previous>>30) + uint32(idx)
	}
	var sides [100][]uint32
	for idx := range sides {
		sides[idx] = sideRing(keys, random.next())
	}
	heads := make([][]uint32, len(keys))
	for idx := range heads {
		heads[idx] = make([]uint32, 0, CellsPerReal)
	}
	length := CellsPerReal * len(keys)
	shift := 32 - bits.Len(uint(length-1))
	assigned := 0
	for raw := uint32(0); assigned < length; raw++ {
		position := bits.Reverse32(raw) >> shift
		if int(position) >= length {
			continue
		}
		owner := sides[assigned%len(sides)][random.next()%sideLength]
		heads[owner] = append(heads[owner], position)
		assigned++
		if assigned%(16*len(keys)) != 0 {
			continue
		}
		target, receiver := assigned/len(keys), 0
		for donor := range heads {
			for len(heads[donor]) > target {
				for len(heads[receiver]) >= target {
					receiver++
				}
				last := len(heads[donor]) - 1
				heads[receiver] = append(heads[receiver], heads[donor][last])
				heads[donor] = heads[donor][:last]
			}
		}
	}
	return heads
}

// Every real adds a whole number of words to the cyclic bitmap.
func (m *Selector) mark(position uint32, on bool) {
	word := &m.active[position/64]
	mask := uint64(1) << (position % 64)
	if on {
		*word |= mask
	} else {
		*word &^= mask
	}
}

// patch replaces exactly the cyclic interval up to the next active head.
func (m *Selector) patch(position, owner uint32, on bool) error {
	length := uint32(len(m.lookup))
	m.mark(position, on)
	if !on {
		previous := position
		if previous == 0 {
			previous = length
		}
		owner = m.lookup[previous-1]
	}
	// The entire interval belonged to one head before the patch.
	previous := m.lookup[position]
	if previous == owner {
		return nil
	}
	var changed uint32
	for changed < length {
		// Stop before the next head or at the word boundary.
		offset := position % 64
		remaining := m.active[position/64] >> (offset + 1)
		count := min(64-offset, 1+uint32(bits.TrailingZeros64(remaining)), length-changed)
		interval := m.lookup[position : position+count]
		for idx := range interval {
			interval[idx] = owner
		}
		changed += count
		position += count
		if position == length {
			position = 0
		}
		if remaining != 0 || m.active[position/64]&1 != 0 {
			break
		}
	}
	from := &m.invalidCells
	if previous != invalid {
		if previous >= uint32(len(m.counts)) {
			return errors.New("invalid previous WLC owner")
		}
		from = &m.counts[previous]
	}
	if *from < changed || owner >= uint32(len(m.counts)) || m.counts[owner] > length-changed {
		return errors.New("inconsistent WLC interval counts")
	}
	*from -= changed
	m.counts[owner] += changed
	return nil
}

func (m *Selector) adjust(total uint64) error {
	for _, enable := range []bool{true, false} {
		for idx, request := range m.requested {
			target := uint64(request) * uint64(len(m.lookup)) / total
			if enable {
				for uint64(m.counts[idx]) < 9*target/10 && m.enabled[idx] < CellsPerReal {
					if err := m.patch(m.heads[idx][m.enabled[idx]], uint32(idx), true); err != nil {
						return err
					}
					m.enabled[idx]++
				}
			} else {
				for uint64(m.counts[idx]) > 11*target/10 && m.enabled[idx] > 0 {
					m.enabled[idx]--
					if err := m.patch(m.heads[idx][m.enabled[idx]], uint32(idx), false); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// Build prepares Make or Update without changing the last committed selector.
// Keys are canonical binary identities supplied in authored order.
func Build(previous *Selector, keys []string, weights []uint32) (*Selector, []uint32, error) {
	return BuildInto(previous, keys, weights, nil)
}

// BuildInto writes the authored ring into private candidate storage if supplied.
// The selector never retains that storage. Discard its contents on error.
func BuildInto(previous *Selector, keys []string, weights, ring []uint32) (*Selector, []uint32, error) {
	if len(keys) != len(weights) || len(keys) > MaxBindings {
		return nil, nil, errors.New("invalid WLC geometry")
	}
	length := len(keys) * CellsPerReal
	if ring != nil && len(ring) != length {
		return nil, nil, errors.New("invalid WLC ring capacity")
	}
	canonical := slices.Clone(keys)
	slices.Sort(canonical)
	indices := make(map[string]int, len(keys))
	for idx, key := range canonical {
		if key == "" || idx > 0 && key == canonical[idx-1] || weights[idx] > 100 {
			return nil, nil, errors.New("invalid WLC binding")
		}
		indices[key] = idx
	}
	authored := make([]uint32, len(keys))
	for idx, key := range keys {
		authored[indices[key]] = uint32(idx)
	}
	if previous != nil && slices.Equal(canonical, previous.keys) {
		return previous.update(authored, weights, ring)
	}
	next := &Selector{
		keys: canonical, heads: makeHeads(canonical),
		requested: make([]uint32, len(keys)), enabled: make([]uint32, len(keys)),
		active: make([]uint64, length/64), lookup: make([]uint32, length),
		counts: make([]uint32, len(keys)), invalidCells: uint32(length),
	}
	for idx := range next.lookup {
		next.lookup[idx] = invalid
	}
	var total uint64
	// Mark all new heads first so adjacent changes never repaint one another.
	for idx, index := range authored {
		request := 16 * weights[index]
		next.enabled[idx], next.requested[idx] = request, request
		total += uint64(request)
		for _, position := range next.heads[idx][:request] {
			next.mark(position, true)
		}
	}
	if total == 0 {
		return next, nil, nil
	}
	for idx, count := range next.enabled {
		for _, position := range next.heads[idx][:count] {
			if err := next.patch(position, uint32(idx), true); err != nil {
				return nil, nil, err
			}
		}
	}
	if err := next.adjust(total); err != nil {
		return nil, nil, err
	}
	if ring == nil {
		ring = make([]uint32, length)
	}
	histogram := make([]uint32, len(keys))
	for idx, owner := range next.lookup {
		if owner >= uint32(len(authored)) {
			return nil, nil, errors.New("invalid WLC lookup owner")
		}
		ring[idx] = authored[owner]
		histogram[owner]++
	}
	if next.invalidCells != 0 || !slices.Equal(histogram, next.counts) {
		return nil, nil, errors.New("inconsistent WLC lookup counts")
	}
	return next, ring, nil
}

// Unchanged weights retain their adjusted prefixes. Only newly enabled heads
// need a new owner; the other heads still own their original positions.
func (m *Selector) update(authored, weights, ring []uint32) (*Selector, []uint32, error) {
	next := &Selector{
		keys: m.keys, heads: m.heads,
		requested: slices.Clone(m.requested), enabled: slices.Clone(m.enabled),
		active: slices.Clone(m.active), lookup: make([]uint32, len(m.lookup)),
		counts: make([]uint32, len(m.keys)),
	}
	var total uint64
	for idx, index := range authored {
		request := 16 * weights[index]
		total += uint64(request)
		if request == m.requested[idx] {
			continue
		}
		enabled := m.enabled[idx]
		for _, position := range m.heads[idx][min(request, enabled):max(request, enabled)] {
			next.mark(position, request > enabled)
			if request > enabled {
				next.lookup[position] = uint32(idx)
			}
		}
		next.requested[idx], next.enabled[idx] = request, request
	}
	if total == 0 {
		next.invalidCells = uint32(len(next.lookup))
		for idx := range next.lookup {
			next.lookup[idx] = invalid
		}
		return next, nil, nil
	}
	if ring == nil {
		ring = make([]uint32, len(next.lookup))
	}
	if err := next.writeIntervals(m, authored, ring); err != nil {
		return nil, nil, err
	}
	return next, ring, nil
}

// Resolve cyclic predecessors before parallel writes. Each part then reads
// and overwrites new heads only inside its own word-aligned range.
func (m *Selector) writeIntervals(previous *Selector, authored, ring []uint32) error {
	parts := min(4, runtime.GOMAXPROCS(0), 1+len(ring)/(1<<20))
	boundary := func(part int) int { return part * len(m.active) / parts }
	head := func(position int) uint32 {
		if previous.active[position/64]&(uint64(1)<<(position%64)) != 0 {
			return previous.lookup[position]
		}
		return m.lookup[position]
	}
	starts := make([]uint32, parts)
	for part := range parts {
		starts[part] = invalid
		for offset := 1; offset <= len(m.active); offset++ {
			word := (boundary(part) + len(m.active) - offset) % len(m.active)
			if mask := m.active[word]; mask != 0 {
				starts[part] = head(64*word + 63 - bits.LeadingZeros64(mask))
				break
			}
		}
	}
	// The first bin counts unowned cells in a previously empty ring.
	stride := len(authored) + 1
	prior, current := make([]uint32, parts*stride), make([]uint32, parts*stride)
	write := func(part int) error {
		before := prior[part*stride : (part+1)*stride]
		after := current[part*stride : (part+1)*stride]
		owner := starts[part]
		first, stop := boundary(part)*64, boundary(part+1)
		for word := boundary(part); word <= stop; word++ {
			// A synthetic head at the exclusive end closes the final interval.
			mask := uint64(1)
			if word < stop {
				mask = m.active[word]
			}
			for ; mask != 0; mask &= mask - 1 {
				end := word*64 + bits.TrailingZeros64(mask)
				if owner >= uint32(len(authored)) {
					return errors.New("invalid WLC head owner")
				}
				value := authored[owner]
				after[owner] += uint32(end - first)
				for idx := first; idx < end; idx++ {
					bin := previous.lookup[idx] + 1
					if bin >= uint32(stride) {
						return errors.New("invalid WLC lookup owner")
					}
					before[bin]++
					m.lookup[idx], ring[idx] = owner, value
				}
				if word < stop {
					owner, first = head(end), end
				}
			}
		}
		return nil
	}
	if parts == 1 {
		if err := write(0); err != nil {
			return err
		}
	} else {
		var group errgroup.Group
		for part := range parts {
			group.Go(func() error { return write(part) })
		}
		if err := group.Wait(); err != nil {
			return err
		}
	}
	for offset := stride; offset < len(prior); offset += stride {
		for idx := range stride {
			prior[idx] += prior[offset+idx]
			current[idx] += current[offset+idx]
		}
	}
	if prior[0] != previous.invalidCells || !slices.Equal(prior[1:stride], previous.counts) {
		return errors.New("inconsistent WLC lookup counts")
	}
	copy(m.counts, current[:len(authored)])
	return nil
}
