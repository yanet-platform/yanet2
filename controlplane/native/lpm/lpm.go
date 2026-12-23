//go:build linux && (amd64 || arm64)

// Package lpm builds the longest-prefix-match trees of common/lpm.h in
// shared memory, for the dataplane's lookup to read.
//
// A tree maps ranges of big-endian keys to values through pages of 256
// slots, one page per key byte. A slot holds a value or the index of its
// child page, counted from the first page. A Builder grows a tree in Go
// memory, and its build copies the pages into one virtual slice of the
// entity that owns the tree, sized once, laid out as the lpm struct of
// common/lpm.h, which the dataplane's lookups read.
//
// The tree starts at page 0, its root. A builder may hold further roots,
// each the start of a tree of its own over the same pages, so one slice
// holds a forest of trees that a reader looks up from the root it names.
package lpm

import (
	"bytes"
	"fmt"
	"net/netip"
	"slices"
	"unsafe"

	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	// valueFlag marks a slot holding a value rather than a child page
	// (LPM_VALUE_FLAG).
	valueFlag = 1
	// maxKeySize is the longest key in bytes, that of an IPv6 address
	// (LPM_KEY_SIZE_MAX).
	maxKeySize = 16
	// maxValue is the largest value a tree maps.
	maxValue = InvalidValue - 1
	// maxPages is the most pages a tree indexes: a child's slot keeps its
	// index shifted past the flag in 32 bits.
	maxPages = 1 << 31
	// chunkPages is the number of pages a builder takes from the Go heap
	// at a time.
	chunkPages = 64
)

// InvalidValue is the value of a key no insert maps (LPM_VALUE_INVALID):
// a slot of all ones read past its flag.
const InvalidValue uint32 = 0x7fffffff

// pageSlice views the page descriptor of a tree as the virtual slice of
// pages it holds.
func pageSlice(pages *layout.ShmVmapDesc) *shm.VSlice[layout.LpmPage] {
	return (*shm.VSlice[layout.LpmPage])(unsafe.Pointer(pages))
}

// Builder is a tree in Go memory, which grows a page at a time with the
// inserts and is built into shared memory once at its final size.
//
// Its pages sit in chunks that never move, so a page keeps its address
// while the tree grows.
type Builder struct {
	chunks []*[chunkPages]layout.LpmPage
	count  uint64
	// roots holds the index of every root page in ascending order, page 0
	// first.
	roots []uint32
	// keySize is the size of every key of the builder's trees, which its
	// first insert fixes, or 0 before it.
	keySize int
}

// NewBuilder returns the builder of an empty tree: a root page whose
// slots map no value.
func NewBuilder() *Builder {
	m := &Builder{}
	_, _ = m.NewRoot()
	return m
}

// NewRoot appends a root page whose slots map no value and returns its
// index, the root of a further tree that inserts into it build and that
// a lookup from it reads.
//
// A tree that indexes no more pages is refused.
func (m *Builder) NewRoot() (uint32, error) {
	index, root, err := m.newPage()
	if err != nil {
		return 0, err
	}
	fill(root, ^uint32(0))
	m.roots = append(m.roots, uint32(index))
	return uint32(index), nil
}

// page returns the page of that index.
func (m *Builder) page(index uint64) *layout.LpmPage {
	return &m.chunks[index/chunkPages][index%chunkPages]
}

// newPage appends a page to the tree and returns its index and the page,
// for the caller to fill.
//
// A tree that indexes no more pages is refused.
func (m *Builder) newPage() (uint64, *layout.LpmPage, error) {
	index := m.count
	if index == maxPages {
		return 0, nil, fmt.Errorf("prefix tree of %d pages indexes no more", index)
	}
	if index%chunkPages == 0 {
		m.chunks = append(m.chunks, new([chunkPages]layout.LpmPage))
	}
	m.count++
	return index, m.page(index), nil
}

// fill writes the value into every slot of a page.
//
// It copies a run of slots, built on the stack, across the page, so the
// page is written in whole vector stores and never read.
func fill(fresh *layout.LpmPage, value uint32) {
	var run [64]uint32
	for idx := range run {
		run[idx] = value
	}
	for done := 0; done < len(fresh.Values); done += len(run) {
		copy(fresh.Values[done:], run[:])
	}
}

// insertRange is a range insert as every page of its walk reads it.
type insertRange struct {
	From []byte
	To   []byte
	// FromLen is the length of the start up to its last nonzero byte,
	// 0 if none.
	FromLen int
	// ToLen is the length of the end up to its last byte other than
	// 0xff, 0 if none.
	ToLen int
	Leaf  uint32
}

// insertPage writes the value into the slots of one page the range
// covers, in key order.
//
// The flags tell whether the key prefix leading to the page equals the
// prefix of the range start and of the range end: only then does the page
// bound the walk, and only its slot on that boundary can cover a subtree
// in part. Such a slot splits its leaf into a page of the old value and
// the walk goes down; any other leaf takes the value. An existing child
// page is always walked and never collapsed, so the tree only grows.
func (m *Builder) insertPage(insert *insertRange, current *layout.LpmPage, hop int, onFrom, onTo bool) error {
	first, last := 0x00, 0xff
	if onFrom {
		first = int(insert.From[hop])
	}
	if onTo {
		last = int(insert.To[hop])
	}
	lastHop := hop+1 == len(insert.From)

	for key := first; key <= last; key++ {
		slot := &current.Values[key]
		keyFrom := onFrom && key == first
		keyTo := onTo && key == last

		if leaf := *slot; leaf&valueFlag != 0 {
			partial := !lastHop &&
				((keyFrom && insert.FromLen > hop+1) || (keyTo && insert.ToLen > hop+1))
			if !partial {
				*slot = insert.Leaf
				continue
			}
			index, child, err := m.newPage()
			if err != nil {
				return err
			}
			// The new page takes the old value in every slot, so the
			// broader range is kept.
			fill(child, leaf)
			*slot = uint32(index) << 1
		}

		if err := m.insertPage(insert, m.page(uint64(*slot>>1)), hop+1, keyFrom, keyTo); err != nil {
			return err
		}
	}
	return nil
}

// Lookup returns the value at key under root zero before Build, or
// InvalidValue if the key is unmapped or has the wrong length.
func (m *Builder) Lookup(key []byte) uint32 {
	if len(key) == 0 || len(key) != m.keySize {
		return InvalidValue
	}
	page := m.page(0)
	for _, octet := range key {
		slot := page.Values[octet]
		if slot&valueFlag != 0 {
			return slot >> 1
		}
		page = m.page(uint64(slot >> 1))
	}
	return InvalidValue
}

// Insert maps the big-endian keys from the start through the end, both
// included, to the value, in the tree of root page 0.
//
// Both keys are as long as every key of the tree, which the first insert
// fixes. Keys of no or differing sizes, longer than 16 bytes or of another
// size than the tree's, and a value above 0x7ffffffe, are refused before the
// tree is touched. A start past the end maps nothing. A later insert
// overwrites the keys it covers. A tree that indexes no more pages fails
// with part of the range mapped.
func (m *Builder) Insert(from, to []byte, value uint32) error {
	return m.InsertInto(0, from, to, value)
}

// InsertInto maps the keys as Insert does, in the tree of the root, which
// NewBuilder or NewRoot returned.
//
// Every tree of a forest takes keys of one size, as its reader looks
// each one up with keys of the slice's size, so the first insert into any
// of them fixes the size for all. A root no builder returned is refused
// before the tree is touched, as are the keys and values Insert refuses.
func (m *Builder) InsertInto(root uint32, from, to []byte, value uint32) error {
	if len(from) == 0 || len(from) > maxKeySize || len(from) != len(to) {
		return fmt.Errorf("prefix tree keys must be of one size from 1 to %d bytes", maxKeySize)
	}
	if m.keySize != 0 && len(from) != m.keySize {
		return fmt.Errorf("prefix tree keys are %d bytes, not %d", m.keySize, len(from))
	}
	if value > maxValue {
		return fmt.Errorf("prefix tree value %#x is above %#x", value, maxValue)
	}
	if _, ok := slices.BinarySearch(m.roots, root); !ok {
		return fmt.Errorf("prefix tree page %d is not a root", root)
	}
	m.keySize = len(from)
	if bytes.Compare(from, to) > 0 {
		return nil
	}

	insert := &insertRange{
		From: from,
		To:   to,
		Leaf: value<<1 | valueFlag,
	}
	for length := len(from); length > 0; length-- {
		if insert.FromLen == 0 && from[length-1] != 0x00 {
			insert.FromLen = length
		}
		if insert.ToLen == 0 && to[length-1] != 0xff {
			insert.ToLen = length
		}
	}
	return m.insertPage(insert, m.page(uint64(root)), 0, true, true)
}

// InsertPrefix maps every address of a prefix's network, host bits
// cleared, to the value.
//
// A tree of IPv4 keys takes an IPv4 prefix and a tree of IPv6 keys any
// other, an IPv4-mapped one included. An invalid prefix, the zero one
// included, is refused before the tree is touched; otherwise it fails as
// the insert of the network's first through last address does.
func (m *Builder) InsertPrefix(prefix netip.Prefix, value uint32) error {
	network, ok := xnetip.NetworkFromPrefix(prefix)
	if !ok {
		return fmt.Errorf("invalid prefix %s", prefix)
	}
	return m.Insert(network.Addr().AsSlice(), network.LastAddr().AsSlice(), value)
}

// Build writes the tree into shared memory: its memory context a child of
// the entity's named name, and its pages one virtual slice from that
// context, of as many pages as the builder holds. Every root keeps its
// index there, so a reader looks each tree up from the root the builder
// returned.
//
// The entity owns the tree and its slice, which splits into extents as the
// entity's dataplane maps them, or stays in one block when it maps none. A
// failure returns every byte it took and leaves the tree zeroed, its context
// unlinked. The builder stays as it was.
func (m *Builder) Build(tree *layout.Lpm, entity *layout.CpEntity, name string) error {
	*tree = layout.Lpm{}
	build := sdk.ForEntity(entity).InitChild(&tree.MemoryContext, name)
	slice := pageSlice(&tree.Pages)
	if err := build.BuildZeroedVSlice(slice, m.count); err != nil {
		shmalloc.ContextFini(&tree.MemoryContext)
		return fmt.Errorf("prefix tree %q of %d pages: %w", name, m.count, err)
	}
	at := uint64(0)
	for pages := range sdk.VSliceExtents(slice) {
		m.copyPages(pages, at)
		at += uint64(len(pages))
	}
	return nil
}

// copyPages copies the pages from an index on into the destination, as
// many as it holds.
func (m *Builder) copyPages(destination []layout.LpmPage, from uint64) {
	for len(destination) > 0 {
		done := copy(destination, m.chunks[from/chunkPages][from%chunkPages:])
		destination = destination[done:]
		from += uint64(done)
	}
}

// Build stores the reachable pages of a class tree in a named child
// context.
//
// The context lives outside the module's fixed header.
func (m *ClassTree) Build(tree *layout.LpmClassTree, entity *layout.CpEntity, name string) error {
	context := shmalloc.AllocNode[layout.MemoryContext](&entity.MemoryContext, 0)
	if context == nil {
		return fmt.Errorf("class tree %q: memory context: %w", name, shmalloc.ErrNoMemory)
	}
	build := sdk.ForEntity(entity).InitChild(context, name)
	tree.MemoryContext.Set(context)
	pages := pageSlice(&tree.Pages)
	if err := build.BuildZeroedVSlice(pages, uint64(len(m.Pages))); err != nil {
		FreeClasses(tree)
		return fmt.Errorf("class tree %q of %d pages: %w", name, len(m.Pages), err)
	}
	remaining := m.Pages
	for extent := range sdk.VSliceExtents(pages) {
		remaining = remaining[copy(extent, remaining):]
	}
	return nil
}
