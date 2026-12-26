//go:build linux && (amd64 || arm64)

package decision

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
)

// The first page of each address level represents a miss for every suffix.
const emptySubtree = 0

// A level grows in blocks of whole pages, so adding a page never moves
// an earlier one. A wide page can occupy a block of its own.
type pageStore struct {
	Width      int
	BlockWords int
	Blocks     [][]uint32
	Offsets    map[string]uint32
}

func newPageStore(width int) pageStore {
	const blockBytes = 64 << 10
	return pageStore{
		Width:      width,
		BlockWords: max(1, blockBytes/wordBytes/width) * width,
		Offsets:    map[string]uint32{},
	}
}

func (m *pageStore) Page(offset int) []uint32 {
	block := m.Blocks[offset/m.BlockWords]
	start := offset % m.BlockWords
	end := start + m.Width
	return block[start:end:end]
}

// Add stores a new page exactly once. Its immutable bytes double as
// the index key, while the caller remains free to reuse the input.
func (m *pageStore) Add(words []uint32) uint32 {
	offset := len(m.Offsets) * m.Width
	if offset%m.BlockWords == 0 {
		m.Blocks = append(m.Blocks, make([]uint32, m.BlockWords))
	}
	page := m.Page(offset)
	copy(page, words)
	data := bytesOf(page)
	key := unsafe.String(unsafe.SliceData(data), len(data))
	m.Offsets[key] = uint32(offset)
	return uint32(offset)
}

// compact copies the reachable pages in insertion order and rewrites
// the parent offsets to point into the resulting level.
//
// The relocation table reuses the index's one word per page. Only the
// current level needs room for both the original and the compact pages.
func (m *compiler) compact(level int, parents []uint32) ([]uint32, error) {
	store := &m.Pages[level]
	count := len(store.Offsets)
	store.Offsets = nil
	offsets := make([]uint32, count)
	var size int
	for _, offset := range parents {
		idx := int(offset) / store.Width
		if offsets[idx] == 0 {
			offsets[idx] = 1
			size += store.Width
		}
	}
	if err := m.reserve(size * wordBytes); err != nil {
		return nil, err
	}
	words := make([]uint32, 0, size)
	for idx, used := range offsets {
		if used == 0 {
			continue
		}
		offsets[idx] = uint32(len(words))
		words = append(words, store.Page(idx*store.Width)...)
	}
	for idx, offset := range parents {
		parents[idx] = offsets[int(offset)/store.Width]
	}
	m.Remaining += count * (store.Width + 1) * wordBytes
	*store = pageStore{}
	return words, nil
}

// initPages reserves offset zero for an empty subtree on both address axes.
// A merge with such a page can skip the entire subtree.
func (m *compiler) initPages() error {
	for level := destinationHigh; level < levels; level++ {
		m.Merged[level] = map[[2]uint32]uint32{}
		empty := make([]uint32, m.Pages[level].Width)
		if level == sourceLow {
			for idx := range empty {
				empty[idx] = classify.InvalidRule
			}
		}
		if _, err := m.intern(level, empty); err != nil {
			return err
		}
		// Interning copies the page. A recursive merge only visits
		// deeper levels, so each level needs one reusable buffer.
		m.Scratch[level] = empty
	}
	return nil
}

// bytesOf exposes words as a lookup key for the lifetime of the input.
func bytesOf(words []uint32) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(words))), wordBytes*len(words))
}

// intern charges each distinct page and its index entry once.
func (m *compiler) intern(level int, words []uint32) (uint32, error) {
	store := &m.Pages[level]
	key := bytesOf(words)
	if offset, ok := store.Offsets[string(key)]; ok {
		return offset, nil
	}
	if err := m.reserve(len(key) + wordBytes); err != nil {
		return 0, err
	}
	return store.Add(words), nil
}

// merge takes the earlier winner for each suffix of two subgraphs.
// A pair shared by many parents is merged only once.
func (m *compiler) merge(level int, left, right uint32) (uint32, error) {
	if left == right || right == emptySubtree {
		return left, nil
	}
	if left == emptySubtree {
		return right, nil
	}
	key := [2]uint32{min(left, right), max(left, right)}
	if offset, ok := m.Merged[level][key]; ok {
		return offset, nil
	}
	if err := m.reserveCache((len(key) + 1) * wordBytes); err != nil {
		return 0, err
	}
	store := &m.Pages[level]
	first := store.Page(int(left))
	second := store.Page(int(right))
	merged := m.Scratch[level]
	for idx := range first {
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
	offset, err := m.intern(level, merged)
	if err != nil {
		return 0, err
	}
	m.Merged[level][key] = offset
	return offset, nil
}
