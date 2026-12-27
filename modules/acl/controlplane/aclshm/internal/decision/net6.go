//go:build linux && (amd64 || arm64)

package decision

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// An address edge contributes an XOR difference to the result. A zero
// base terminates the lookup. Selector holds the next byte position and
// the incoming byte plus one, leaving zero for an unused slot.
type addressEdge struct {
	Value    uint64
	Base     uint32
	Selector uint32
}

type addressBuilder struct {
	budget *buildBudget
	slots  []addressEdge
	bases  []bool
	index  map[string]uint32
}

// WithNet6 compiles both IPv6 projections into the graph. Destination
// leaves yield tags directly, so the tag dictionary can be discarded.
func (m Graph) WithNet6(src, dst *classify.Net6Runs) (Graph, error) {
	if !m.fieldmark {
		return Graph{}, fmt.Errorf("IPv6 projections require field marks")
	}
	budget := buildBudget{limit: maxBuildBytes, remaining: maxBuildBytes}
	for _, words := range m.Levels {
		if err := budget.Reserve(len(words) * wordBytes); err != nil {
			return Graph{}, err
		}
	}
	if err := m.packSources(&budget); err != nil {
		return Graph{}, err
	}
	var err error
	m.net6Source, err = addressTree(src, func(class uint32) uint64 { return uint64(class) }, &budget)
	if err != nil {
		return Graph{}, err
	}
	tags := m.Levels[destinationHigh]
	m.Levels[destinationHigh], err = addressTree(dst, func(class uint32) uint64 {
		return uint64(tags[2*class]) | uint64(tags[2*class+1])<<32
	}, &budget)
	if err != nil {
		return Graph{}, err
	}
	return m, nil
}

func addressTree(runs *classify.Net6Runs, label func(uint32) uint64, budget *buildBudget) ([]uint32, error) {
	builder := addressBuilder{
		budget: budget, slots: make([]addressEdge, 1),
		bases: make([]bool, 1), index: map[string]uint32{},
	}
	lower := make([]addressEdge, len(runs.Lower))
	for idx, row := range runs.Lower {
		edge, err := builder.Build(row, 8, func(class uint32) addressEdge { return addressEdge{Value: label(class)} })
		if err != nil {
			return nil, err
		}
		lower[idx] = edge
	}
	root, err := builder.Build(runs.Upper, 0, func(value uint32) addressEdge {
		if value&classify.Net6RowMark != 0 {
			return lower[value&^classify.Net6RowMark]
		}
		return addressEdge{Value: label(value)}
	})
	if err != nil {
		return nil, err
	}
	return builder.Words(root), nil
}

func (m *addressBuilder) Words(root addressEdge) []uint32 {
	m.slots[0] = root
	const words = int(unsafe.Sizeof(addressEdge{})) / wordBytes
	return unsafe.Slice((*uint32)(unsafe.Pointer(unsafe.SliceData(m.slots))), len(m.slots)*words)
}

// Build descends only into byte intervals containing a change. The first
// run covers the left boundary, which can fall inside an earlier run.
func (m *addressBuilder) Build(runs []classify.Net6Run, pos int, leaf func(uint32) addressEdge) (addressEdge, error) {
	if len(runs) == 1 {
		return leaf(runs[0].Value), nil
	}
	shift := uint(56 - 8*(pos%8))
	var row [256]addressEdge
	start := 0
	mask := (uint64(1) << shift) - 1
	for key := range row {
		if start+1 < len(runs) {
			next := runs[start+1].Start
			if int(byte(next>>shift)) == key && next&mask == 0 {
				start++
			}
		}
		end := start + 1
		for end < len(runs) && byte(runs[end].Start>>shift) == byte(key) {
			end++
		}
		edge, err := m.Build(runs[start:end], pos+1, leaf)
		if err != nil {
			return addressEdge{}, err
		}
		row[key] = edge
		start = end - 1
	}
	return m.intern(&row, uint32(pos))
}

// intern puts the most frequent terminal on the incoming edge. Every
// exception carries the XOR needed to recover its original value. Rows
// with equal differences share storage even if their defaults differ.
func (m *addressBuilder) intern(row *[256]addressEdge, pos uint32) (addressEdge, error) {
	histogram := map[uint64]int{}
	var base uint64
	peak := 0
	uniform := true
	for _, edge := range row {
		if edge != row[0] {
			uniform = false
		}
		if edge.Base == 0 {
			histogram[edge.Value]++
			if histogram[edge.Value] > peak {
				peak = histogram[edge.Value]
				base = edge.Value
			}
		}
	}
	if uniform {
		return row[0], nil
	}
	var changes []addressEdge
	for key, edge := range row {
		if edge.Base == 0 && edge.Value == base {
			continue
		}
		edge.Value ^= base
		edge.Selector |= uint32(key+1) << 8
		changes = append(changes, edge)
	}
	size := len(changes) * int(unsafe.Sizeof(addressEdge{}))
	key := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(changes))), size)
	offset, ok := m.index[string(key)]
	if !ok {
		if err := m.budget.Reserve(size + wordBytes); err != nil {
			return addressEdge{}, err
		}
		var err error
		offset, err = m.place(changes)
		if err != nil {
			return addressEdge{}, err
		}
		m.index[string(key)] = offset
	}
	return addressEdge{Value: base, Base: offset, Selector: pos}, nil
}

// Two different rows cannot share a base. Consequently a slot can only
// match a queried byte if the slot belongs to that row.
func (m *addressBuilder) place(changes []addressEdge) (uint32, error) {
	// Search only the last two rows. A permanent hole near the start
	// must not make every insertion scan the entire array.
	candidate := max(1, len(m.slots)-512)
search:
	for ; candidate < len(m.slots); candidate++ {
		if m.bases[candidate] {
			continue
		}
		for _, edge := range changes {
			idx := candidate + int(edge.Selector>>8) - 1
			if idx < len(m.slots) && m.slots[idx].Selector != 0 {
				continue search
			}
		}
		break
	}
	if extra := candidate + 256 - len(m.slots); extra > 0 {
		if err := m.budget.Reserve(extra * (int(unsafe.Sizeof(addressEdge{})) + 1)); err != nil {
			return 0, err
		}
		m.slots = append(m.slots, make([]addressEdge, extra)...)
		m.bases = append(m.bases, make([]bool, extra)...)
	}
	m.bases[candidate] = true
	for _, edge := range changes {
		m.slots[candidate+int(edge.Selector>>8)-1] = edge
	}
	return uint32(candidate), nil
}

// packSources splits each source page into four independently shared
// pages. A uniform row can return its answer before classifying the source.
//
// Codes above the directory encode the complement of rule+1, including
// a miss. If the code would overlap a valid offset, retain the lookup.
func (m *Graph) packSources(budget *buildBudget) error {
	const size = int(layout.AclFieldmarkPageSize)
	high, low := m.Levels[sourceHigh], m.Levels[sourceLow]
	oldWidth := pageCount(m.Classes[Source])
	width := (int(m.Classes[Source]) + size - 1) / size
	rows := len(high) / oldWidth
	if err := budget.Reserve((rows*(width+1) + len(low)/size) * wordBytes); err != nil {
		return err
	}
	blocks := make([]uint32, len(low)/size)
	offsets := map[string]uint32{}
	var pages []uint32
	for idx := range blocks {
		page := low[idx*size:][:size]
		key := bytesOf(page)
		offset, ok := offsets[string(key)]
		if !ok {
			if err := budget.Reserve((size + 1) * wordBytes); err != nil {
				return err
			}
			offset = uint32(len(pages))
			pages = append(pages, page...)
			offsets[unsafe.String(unsafe.SliceData(key), len(key))] = offset
		}
		blocks[idx] = offset
	}
	directory := make([]uint32, rows*width)
	entries := make([]uint32, rows)
	for row := range rows {
		start := row * width
		uniform := true
		for idx := range width {
			original := high[row*oldWidth+idx*size/pageSize]
			offset := blocks[int(original)/size+idx%(pageSize/size)]
			directory[start+idx] = offset
			if offset != directory[start] {
				uniform = false
			}
		}
		entries[row] = uint32(start)
		if uniform {
			page := pages[directory[start]:][:size]
			code := ^(page[0] + 1)
			for _, value := range page[1:] {
				if value != page[0] {
					uniform = false
					break
				}
			}
			if uniform && code >= uint32(len(directory)) {
				entries[row] = code
			}
		}
	}
	cells := m.Levels[destinationLow]
	if err := budget.Reserve(len(cells) * wordBytes); err != nil {
		return err
	}
	packed := make([]uint32, len(cells))
	for idx, offset := range cells {
		packed[idx] = entries[int(offset)/oldWidth]
	}
	m.Levels[destinationLow] = packed
	m.Levels[sourceHigh], m.Levels[sourceLow] = directory, pages
	return nil
}
