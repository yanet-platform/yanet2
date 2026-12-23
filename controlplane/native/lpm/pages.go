//go:build linux && (amd64 || arm64)

package lpm

import (
	"fmt"
	"math"
	"slices"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	missSlot   = math.MaxUint32
	slotBytes  = 4
	pageSlots  = len(layout.LpmPage{}.Values)
	pageBytes  = pageSlots * slotBytes
	mergeBytes = 3 * slotBytes
	indexBytes = slotBytes + int(unsafe.Sizeof(int(0)))
)

// A layer covers a field and the suffix bits sharing its last byte.
// Unchanged pages all use the same wildcard template.
type layer struct {
	Base    layout.LpmPage
	Changed map[uint32]int
	Pages   []layout.LpmPage
}

// Init repeats the wildcard suffix, a power of two between 1 and 128
// slots, across a full page.
func (m *layer) Init(pattern []uint32) {
	if m.Changed == nil {
		m.Changed = map[uint32]int{}
	}
	clear(m.Changed)
	values := m.Base.Values[:]
	if len(pattern) <= 1 {
		fill(&m.Base, pattern[0])
		return
	}
	for filled := copy(values, pattern); filled < len(values); filled *= 2 {
		copy(values[filled:], values[:filled])
	}
}

// block selects the suffix of one class. Its power-of-two width divides
// a page, so the block always fits in a single page.
func (m *classPages) block(current *layer, class uint32, width int) ([]uint32, error) {
	offset := int(class) * width
	index := uint32(offset / pageSlots)
	position, ok := current.Changed[index]
	if !ok {
		position = len(current.Changed)
		if position == len(current.Pages) {
			if err := m.Reserve(pageBytes + indexBytes); err != nil {
				return nil, err
			}
			current.Pages = append(current.Pages, current.Base)
		} else {
			current.Pages[position] = current.Base
		}
		current.Changed[index] = position
	}
	return current.Pages[position].Values[offset%pageSlots:][:width], nil
}

// classPages owns the immutable prefix pages and caches the result of
// each pairwise merge. All fields share these indexes.
type classPages struct {
	remaining int
	Builder
	offsets map[string]uint32
	merged  map[[2]uint32]uint32
}

func newClassPages(budget int) classPages {
	return classPages{
		remaining: budget,
		offsets:   map[string]uint32{},
		merged:    map[[2]uint32]uint32{},
	}
}

// Reserve charges retained payload. Go map and slice overhead is extra.
func (m *classPages) Reserve(size int) error {
	if size > m.remaining {
		return fmt.Errorf("class tree build limit exceeded: %w", shmalloc.ErrNoMemory)
	}
	m.remaining -= size
	return nil
}

// ReserveGrowth charges a reusable buffer only when it exceeds its previous peak.
func (m *classPages) ReserveGrowth(peak *int, size int) error {
	if size <= *peak {
		return nil
	}
	if err := m.Reserve(size - *peak); err != nil {
		return err
	}
	*peak = size
	return nil
}

// fold consumes full bytes from the right. Only the leading bits of
// the field remain for its parent to combine with the preceding field.
func (m *classPages) fold(current, next *layer, width int) ([]uint32, error) {
	for width >= 8 {
		base, err := m.intern(&current.Base)
		if err != nil {
			return nil, err
		}
		next.Init([]uint32{base})
		for index, position := range current.Changed {
			slot, err := m.intern(&current.Pages[position])
			if err != nil {
				return nil, err
			}
			if slot != base {
				target, err := m.block(next, index, 1)
				if err != nil {
					return nil, err
				}
				target[0] = slot
			}
		}
		current, next = next, current
		width -= 8
	}
	page := &current.Base
	if position, ok := current.Changed[0]; ok {
		page = &current.Pages[position]
	}
	return slices.Clone(page.Values[:1<<width]), nil
}

// intern collapses a constant answer into a prefix. Equal child links
// still need a page because a lookup has to consume this byte.
func (m *classPages) intern(page *layout.LpmPage) (uint32, error) {
	first := page.Values[0]
	if first&valueFlag != 0 && !slices.ContainsFunc(page.Values[1:], func(slot uint32) bool {
		return slot != first
	}) {
		return first, nil
	}
	if slot, ok := m.offsets[string(wordBytes(page.Values[:]))]; ok {
		return slot, nil
	}
	if err := m.Reserve(pageBytes + slotBytes); err != nil {
		return 0, err
	}
	index, stored, err := m.newPage()
	if err != nil {
		return 0, err
	}
	// The stored page never changes. Compaction relocates a separate copy,
	// so the index can use these bytes for the entire build.
	*stored = *page
	slot := uint32(index) << 1
	key := unsafe.String((*byte)(unsafe.Pointer(&stored.Values[0])), pageBytes)
	m.offsets[key] = slot
	return slot, nil
}

// merge chooses the earlier winner for each suffix of two prefixes.
func (m *classPages) merge(left, right uint32) (uint32, error) {
	if left == right || right == missSlot {
		return left, nil
	}
	if left == missSlot {
		return right, nil
	}
	if left&right&valueFlag != 0 {
		return min(left, right), nil
	}
	pair := [2]uint32{min(left, right), max(left, right)}
	if slot, ok := m.merged[pair]; ok {
		return slot, nil
	}
	if err := m.Reserve(mergeBytes); err != nil {
		return 0, err
	}
	var page layout.LpmPage
	for idx := range page.Values {
		slot, err := m.merge(m.child(left, idx), m.child(right, idx))
		if err != nil {
			return 0, err
		}
		page.Values[idx] = slot
	}
	slot, err := m.intern(&page)
	if err == nil {
		m.merged[pair] = slot
	}
	return slot, err
}

func (m *classPages) child(slot uint32, idx int) uint32 {
	if slot&valueFlag != 0 {
		return slot
	}
	return m.page(uint64(slot >> 1)).Values[idx]
}

// compact publishes only reachable pages, with the root at index zero.
//
// Reverse postorder puts parents before children and fixes page order
// independently of the order in which the compiler visited classes.
func (m *classPages) compact(fragment []uint32) ([]layout.LpmPage, error) {
	var root layout.LpmPage
	if len(fragment) == 1 {
		if fragment[0]&valueFlag == 0 {
			root = *m.page(uint64(fragment[0] >> 1))
		} else {
			fill(&root, fragment[0])
		}
	} else {
		fill(&root, missSlot)
		copy(root.Values[:], fragment)
	}
	if err := m.Reserve(len(m.offsets) * (slotBytes + int(unsafe.Sizeof(&root)))); err != nil {
		return nil, err
	}
	links := make([]uint32, len(m.offsets))
	var order []*layout.LpmPage
	var visit func(*layout.LpmPage)
	visit = func(page *layout.LpmPage) {
		for _, slot := range page.Values {
			if slot&valueFlag == 0 && links[slot>>1] == 0 {
				visit(m.page(uint64(slot >> 1)))
				links[slot>>1] = uint32(len(order))
			}
		}
		order = append(order, page)
	}
	visit(&root)
	if err := m.Reserve(len(order) * pageBytes); err != nil {
		return nil, err
	}
	pages := make([]layout.LpmPage, len(order))
	for idx, source := range order {
		page := &pages[len(order)-1-idx]
		for pos, slot := range source.Values {
			if slot&valueFlag == 0 {
				slot = (uint32(len(order)) - links[slot>>1]) << 1
			}
			page.Values[pos] = slot
		}
	}
	return pages, nil
}
