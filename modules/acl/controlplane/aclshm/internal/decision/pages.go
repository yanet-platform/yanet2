//go:build linux && (amd64 || arm64)

package decision

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
)

// The first page of each address level represents a miss for every suffix.
const emptySubtree = 0

// A page table stores immutable pages in the order they were first used.
// Each address level has its own scratch space for one row or merge.
type pageTable struct {
	Budget  buildBudget
	stores  [levels]pageStore
	scratch [levels][]uint32
	merged  [levels]map[[2]uint32]uint32

	Ports        []uint32
	Destinations []uint32
	leaves       [][pageSize]uint32
}

func newPageTable(classes Classes, budget buildBudget) (*pageTable, error) {
	destinations := pageCount(classes[Destination])
	sources := pageCount(classes[Source])
	m := &pageTable{
		Budget: budget,
		stores: [levels]pageStore{
			portLevel:       newPageStore(int(classes[DestinationPort])),
			destinationHigh: newPageStore(destinations),
			destinationLow:  newPageStore(pageSize),
			sourceHigh:      newPageStore(sources),
			sourceLow:       newPageStore(pageSize),
		},
		Ports:        make([]uint32, classes[DestinationPort]),
		Destinations: make([]uint32, destinations*pageSize),
		leaves:       make([][pageSize]uint32, sources),
	}
	return m, m.initEmptyRows()
}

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

// Compact releases the build caches and copies only reachable pages.
func (m *pageTable) Compact(classes Classes, root []uint32) (Graph, error) {
	clear(m.merged[:])
	m.Budget.ReleaseTemporary()
	graph := Graph{Classes: classes}
	graph.Levels[rootLevel] = root
	for level := portLevel; level < levels; level++ {
		words, err := m.compactLevel(level, graph.Levels[level-1])
		if err != nil {
			return Graph{}, err
		}
		graph.Levels[level] = words
	}
	return graph, nil
}

// compactLevel copies the reachable pages in insertion order and rewrites
// the parent offsets to point into the resulting level.
//
// The relocation table reuses the index's one word per page. Only the
// current level needs room for both the original and the compact pages.
func (m *pageTable) compactLevel(level int, parents []uint32) ([]uint32, error) {
	store := &m.stores[level]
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
	if err := m.Budget.Reserve(size * wordBytes); err != nil {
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
	m.Budget.Release(count * (store.Width + 1) * wordBytes)
	*store = pageStore{}
	return words, nil
}

// initEmptyRows reserves offset zero for an empty subtree on both address axes.
// A merge with such a page can skip the entire subtree.
func (m *pageTable) initEmptyRows() error {
	for level := destinationHigh; level < levels; level++ {
		m.merged[level] = map[[2]uint32]uint32{}
		empty := make([]uint32, m.stores[level].Width)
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
		m.scratch[level] = empty
	}
	return nil
}

// bytesOf exposes words as a lookup key for the lifetime of the input.
func bytesOf(words []uint32) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(words))), wordBytes*len(words))
}

// intern charges each distinct page and its index entry once.
func (m *pageTable) intern(level int, words []uint32) (uint32, error) {
	store := &m.stores[level]
	key := bytesOf(words)
	if offset, ok := store.Offsets[string(key)]; ok {
		return offset, nil
	}
	if err := m.Budget.Reserve(len(key) + wordBytes); err != nil {
		return 0, err
	}
	return store.Add(words), nil
}
