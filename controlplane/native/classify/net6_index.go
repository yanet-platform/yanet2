//go:build linux && (amd64 || arm64)

package classify

import (
	"fmt"
	"math"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	net6Leaf      = 2 * Net6RowMark
	net6Child     = 3 * Net6RowMark
	net6LeafWords = 8
)

// net6Index cuts a sorted partition at successive address bytes. Start
// zero supplies the value before the first change.
type net6Index struct {
	Starts    []uint64
	Values    []uint32
	Words     []uint32
	Available int
}

// buildNet6Index writes the index of one address half. Use a two-byte
// root once a leaf per change would take as much space as that root.
func buildNet6Index(
	array *layout.ClassifyNet6Array,
	entity *layout.CpEntity,
	name string,
	half intervals[uint64],
	outputs []uint32,
) (byte, error) {
	// Adjacent intervals can coalesce after first-match merging.
	starts := half.Starts[:0]
	values := half.Classes[:0]
	for idx, value := range half.Classes {
		if outputs != nil {
			value = outputs[value]
		}
		if len(values) == 0 || values[len(values)-1] != value {
			starts = append(starts, half.Starts[idx])
			values = append(values, value)
		}
	}
	index := net6Index{
		Starts:    starts,
		Values:    values,
		Available: int(shmalloc.FreeSize(entity.MemoryContext.BlockAllocator.Get()) / 4),
	}
	shift := 56
	if len(starts)*net6LeafWords >= 1<<16 {
		shift = 48
	}
	if _, err := index.BuildPage(0, shift, 1, len(starts)); err != nil {
		return 0, fmt.Errorf("index %q: %w", name, err)
	}
	cursor, err := initNet6Array(array, entity, name, uint64(len(index.Words)))
	if err != nil {
		return 0, err
	}
	cursor.Write(index.Words)
	return byte(shift), nil
}

// checkSize bounds the scratch index by both the offset width and the
// space available to publish it.
func (m *net6Index) checkSize(extra int) error {
	if len(m.Words)+extra > Net6RowMark {
		return fmt.Errorf("IPv6 index exceeds %d words: %w", Net6RowMark, ErrInvalidRule)
	}
	if len(m.Words)+extra > m.Available {
		return shmalloc.ErrNoMemory
	}
	return nil
}

// BuildPage fills a page with the value at each bucket start, a pair of
// boundaries within the bucket or the offset of a finer page.
func (m *net6Index) BuildPage(prefix uint64, shift, first, end int) (uint32, error) {
	width := 256
	if len(m.Words) == 0 {
		width = 1 << (64 - shift)
	}
	offset := len(m.Words)
	if err := m.checkSize(width); err != nil {
		return 0, err
	}
	m.Words = append(m.Words, make([]uint32, width)...)
	for idx := range width {
		bucket := prefix + uint64(idx)
		if first < end && m.Starts[first] == bucket<<shift {
			first++
		}
		begin := first
		for first < end && m.Starts[first]>>shift == bucket {
			first++
		}
		var slot uint32
		switch first - begin {
		case 0:
			slot = m.Values[begin-1]
		case 1, 2:
			if err := m.checkSize(net6LeafWords); err != nil {
				return 0, err
			}
			slot = net6Leaf | uint32(len(m.Words))
			lower, upper := m.Starts[begin], uint64(math.MaxUint64)
			if first-begin == 2 {
				upper = m.Starts[begin+1]
			}
			m.Words = append(
				m.Words,
				uint32(lower), uint32(lower>>32), uint32(upper), uint32(upper>>32),
				m.Values[begin-1], m.Values[begin], m.Values[first-1], 0,
			)
		default:
			child, err := m.BuildPage(bucket<<8, shift-8, begin, first)
			if err != nil {
				return 0, err
			}
			slot = net6Child | child
		}
		m.Words[offset+idx] = slot
	}
	return uint32(offset), nil
}

// initNet6Array allocates the words of an index or join table in a child
// context. The caller frees the attribute on any failure.
func initNet6Array(array *layout.ClassifyNet6Array, entity *layout.CpEntity, name string, words uint64) (cellCursor, error) {
	context := shmalloc.AllocNode[layout.MemoryContext](&entity.MemoryContext, 0)
	if context == nil {
		return cellCursor{}, fmt.Errorf("IPv6 array %q: memory context: %w", name, shmalloc.ErrNoMemory)
	}
	build := sdk.ForEntity(entity).InitChild(context, name)
	array.MemoryContext.Set(context)
	cells := cellSlice(&array.Words)
	if err := build.BuildZeroedVSlice(cells, words); err != nil {
		return cellCursor{}, fmt.Errorf("IPv6 array %q of %d words: %w", name, words, err)
	}
	return newCellCursor(cells), nil
}

// Write copies consecutive words into the slice across extent boundaries.
func (m *cellCursor) Write(words []uint32) {
	for len(words) != 0 {
		run := m.Next(len(words))
		words = words[copy(run, words):]
	}
}
