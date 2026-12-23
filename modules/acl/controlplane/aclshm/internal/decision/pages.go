package decision

import (
	"math"
	"unsafe"
)

// initPages reserves offset zero for an empty subtree on both address axes.
// A merge with such a page can skip the entire subtree.
func (m *compiler) initPages() error {
	m.Offsets[portLevel] = map[string]uint32{}
	for level := destinationHigh; level < levels; level++ {
		m.Offsets[level] = map[string]uint32{}
		m.Merged[level] = map[[2]uint32]uint32{}
		empty := make([]uint32, m.Widths[level])
		if level == sourceLow {
			for idx := range empty {
				empty[idx] = math.MaxUint32
			}
		}
		if _, err := m.intern(level, empty); err != nil {
			return err
		}
	}
	return nil
}

// compact drops intermediate pages used only while merging common and
// individual rules. Once a level has been reduced, every offset in it
// names a reachable page in the next level.
func (m *compiler) compact() {
	for level := portLevel; level < len(m.Graph); level++ {
		parents, words := m.Graph[level-1], m.Graph[level]
		width := m.Widths[level]
		offsets := make([]uint32, len(words)/width)
		for _, offset := range parents {
			offsets[int(offset)/width] = 1
		}
		end := 0
		for idx, used := range offsets {
			if used == 0 {
				continue
			}
			offsets[idx] = uint32(end)
			if idx*width != end {
				copy(words[end:], words[idx*width:][:width])
			}
			end += width
		}
		m.Graph[level] = words[:end]
		for idx, offset := range parents {
			parents[idx] = offsets[int(offset)/width]
		}
	}
}

// bytesOf exposes words as a lookup key. Inserting a string in a map
// takes a copy, so the caller may refill the words immediately.
func bytesOf(words []uint32) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(words))), u32Size*len(words))
}

// intern returns a page's word offset. The level and the cache each keep
// one copy, so the caller may reuse the input as soon as the call returns.
func (m *compiler) intern(level int, words []uint32) (uint32, error) {
	key := bytesOf(words)
	if offset, ok := m.Offsets[level][string(key)]; ok {
		return offset, nil
	}
	if err := m.reserve(2*len(key) + u32Size); err != nil {
		return 0, err
	}
	offset := uint32(len(m.Graph[level]))
	m.Graph[level] = append(m.Graph[level], words...)
	m.Offsets[level][string(key)] = offset
	return offset, nil
}

// merge takes the earlier winner for each suffix of two subgraphs.
// A pair shared by many parents is merged only once.
func (m *compiler) merge(level int, left, right uint32) (uint32, error) {
	if left == right || right == 0 {
		return left, nil
	}
	if left == 0 {
		return right, nil
	}
	key := [2]uint32{min(left, right), max(left, right)}
	if offset, ok := m.Merged[level][key]; ok {
		return offset, nil
	}
	if err := m.reserve(3 * u32Size); err != nil {
		return 0, err
	}
	width := m.Widths[level]
	first := m.Graph[level][left:][:width]
	second := m.Graph[level][right:][:width]
	var merged [pageSize]uint32
	for idx := range width {
		if level == sourceLow {
			merged[idx] = min(first[idx], second[idx])
			continue
		}
		offset, err := m.merge(level+1, first[idx], second[idx])
		if err != nil {
			return 0, err
		}
		merged[idx] = offset
	}
	offset, err := m.intern(level, merged[:width])
	if err == nil {
		m.Merged[level][key] = offset
	}
	return offset, err
}
