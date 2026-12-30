//go:build linux && (amd64 || arm64)

package classify

import (
	"bytes"
	"fmt"
	"hash/maphash"
	"math"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const net6PageSize = uint64(layout.Net6PageSize)

type net6Page [net6PageSize]uint32

// net6Join holds the values to publish in both interval indexes and
// the table shared by the high classes that depend on the low half.
type net6Join struct {
	High, Low []uint32
	Table     net6Table
}

// mergeColumns groups low classes that agree on every high class.
// Constant rows resolve directly in the high index.
func (m *PendingNet6) mergeColumns(high []uint32) (partition, error) {
	var intersection classIntersection
	err := m.sweep.SplitRows(m.regionValues, func(idx uint32, row []uint32) error {
		if bytes.Equal(valueBytes(row[:len(row)-1]), valueBytes(row[1:])) {
			high[idx] = row[0]
		} else {
			intersection.Add(row)
		}
		return nil
	})
	return numberColumns(intersection.First), err
}

// buildJoin chooses one shared low index before packing any rows.
//
// Equal columns carry no information that could distinguish two rows.
// Keeping one representative of each group preserves exact row equality.
func (m *PendingNet6) buildJoin(merge bool) (net6Join, error) {
	// The sweep has its own geometry, so the high index can reuse the
	// region buffer while later passes supply the split rows.
	join := net6Join{High: m.highRegions}
	for high, region := range join.High {
		if region != none {
			join.High[high] = m.regionValues[region]
		}
	}
	if m.sweep.RowCount == 0 {
		return join, nil
	}

	var columns partition
	width := m.lo.ClassCount
	if merge {
		var err error
		columns, err = m.mergeColumns(join.High)
		if err != nil || len(columns.First) == 0 {
			return join, err
		}
		width = uint32(len(columns.First))
		join.Low = columns.Classes
	}

	available := uint64(shmalloc.FreeSize(m.entity.MemoryContext.BlockAllocator.Get())) / 4
	table, err := newNet6Table(m.sweep.RowCount, width, available, merge)
	if err != nil {
		return net6Join{}, err
	}
	err = m.sweep.SplitRows(m.regionValues, func(high uint32, row []uint32) error {
		if join.High[high] != none {
			return nil
		}
		if merge {
			row = columns.Project(row)
		}
		number, err := table.AddRow(row)
		if err != nil {
			return err
		}
		join.High[high] = Net6RowMark | number
		return nil
	})
	join.Table = table
	return join, err
}

// net6Table numbers distinct pages in order of first use. A row is
// identified exactly by its run of page numbers in the directory.
type net6Table struct {
	rows, columns        uint32
	pages                map[net6Page]uint32
	directory            []uint32
	pageWords, available uint64
	merge                bool
	index                hashIndex
	seed                 maphash.Seed
}

func newNet6Table(rows, columns uint32, available uint64, merge bool) (net6Table, error) {
	m := net6Table{
		columns: columns, pages: map[net6Page]uint32{},
		pageWords: net6PageSize / 2, available: available, merge: merge,
	}
	if merge {
		m.index = newHashIndex()
		m.seed = maphash.MakeSeed()
	} else {
		entries := uint64(rows) * ((uint64(columns) + net6PageSize - 1) / net6PageSize)
		if (entries+1)/2 > available {
			return net6Table{}, fmt.Errorf("IPv6 directory of %d entries: %w", entries, shmalloc.ErrNoMemory)
		}
		m.directory = make([]uint32, 0, entries)
	}
	return m, nil
}

// AddRow reuses a matching row only after comparing every page number.
func (m *net6Table) AddRow(row []uint32) (uint32, error) {
	start := len(m.directory)
	for part := range slices.Chunk(row, int(net6PageSize)) {
		number, err := m.pageNumber(part)
		if err != nil {
			return 0, err
		}
		m.directory = append(m.directory, number)
	}
	if m.merge {
		key := m.directory[start:]
		hash := uint32(maphash.Bytes(m.seed, valueBytes(key)))
		number := m.index.Find(hash, func(candidate uint32) bool {
			offset := int(candidate) * len(key)
			return slices.Equal(key, m.directory[offset:offset+len(key)])
		})
		if number != none {
			m.directory = m.directory[:start]
			return number, nil
		}
		m.index.Add(hash)
	}
	if err := m.checkSize(); err != nil {
		return 0, err
	}
	number := m.rows
	m.rows++
	return number, nil
}

func (m *net6Table) pageNumber(part []uint32) (uint32, error) {
	var page net6Page
	copy(page[:], part)
	if number, ok := m.pages[page]; ok {
		return number, nil
	}
	if len(m.pages) == math.MaxUint32 {
		return 0, fmt.Errorf("too many distinct IPv6 pages: %w", ErrInvalidRule)
	}
	number := uint32(len(m.pages))
	m.pages[page] = number
	if m.pageWords < net6PageSize && slices.Max(part) > math.MaxUint16 {
		m.pageWords = net6PageSize
	}
	return number, m.checkSize()
}

func (m *net6Table) checkSize() error {
	if words := m.words(); words > m.available {
		return fmt.Errorf("IPv6 table of %d words: %w", words, shmalloc.ErrNoMemory)
	}
	return nil
}

func (m *net6Table) words() uint64 {
	entries := uint64(len(m.directory))
	if len(m.pages) <= 1<<16 {
		entries = (entries + 1) / 2
	}
	return entries + uint64(len(m.pages))*m.pageWords
}

// Commit writes pages backwards from the directory so the reader can
// address both with one pointer.
func (m *net6Table) Commit(attr *layout.ClassifyAttrNet6, entity *layout.CpEntity, name string) error {
	if m.rows == 0 {
		return nil
	}
	attr.Rows, attr.Columns = m.rows, m.columns
	cursor, err := initCells(&attr.Comb.MemoryContext, &attr.Comb.Words, entity, name, m.words())
	if err != nil {
		return err
	}
	attr.PageCount = uint32(len(m.pages))
	if attr.PageCount > 1<<16 {
		attr.WidePages = 1
	} else {
		m.directory = net6Pack(m.directory)
	}
	if m.pageWords == net6PageSize {
		attr.WideClasses = 1
	}
	pool := sliceRows(cursor, attr.PageCount, uint32(m.pageWords))
	for page, number := range m.pages {
		cells := page[:]
		if attr.WideClasses == 0 {
			cells = net6Pack(cells)
		}
		copy(pool[attr.PageCount-1-number], cells)
	}
	cursor = commitSliceRows(cursor, pool)
	cursor.Write(m.directory)
	return nil
}

// net6Pack puts pairs of 16-bit entries in consecutive words in place.
func net6Pack(entries []uint32) []uint32 {
	for idx := range len(entries) / 2 {
		entries[idx] = entries[2*idx] | entries[2*idx+1]<<16
	}
	if len(entries)%2 != 0 {
		entries[len(entries)/2] = entries[len(entries)-1]
	}
	return entries[:(len(entries)+1)/2]
}
