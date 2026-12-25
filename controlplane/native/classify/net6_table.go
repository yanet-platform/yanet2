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

// net6Join keeps the first row and column of each equivalence class.
// An empty partition preserves the original numbering.
type net6Join struct {
	Rows, Columns partition
}

// net6Table numbers distinct pages in order of first use. A row is
// identified exactly by its run of page numbers in the directory.
type net6Table struct {
	Pages     map[net6Page]uint32
	Directory []uint32
	PageWords uint64
	// The final dimensions and budget apply after column merging.
	Entries, Available uint64
}

func newNet6Table() net6Table {
	return net6Table{Pages: map[net6Page]uint32{}, PageWords: net6PageSize / 2}
}

func (m *net6Table) Append(row []uint32) error {
	for part := range slices.Chunk(row, int(net6PageSize)) {
		var page net6Page
		copy(page[:], part)
		number, ok := m.Pages[page]
		if !ok {
			if len(m.Pages) == math.MaxUint32 {
				return fmt.Errorf("too many distinct IPv6 pages: %w", ErrInvalidRule)
			}
			number = uint32(len(m.Pages))
			m.Pages[page] = number
			if m.PageWords < net6PageSize && slices.Max(part) > math.MaxUint16 {
				m.PageWords = net6PageSize
			}
			if m.Entries != 0 && m.Words() > m.Available {
				return fmt.Errorf("IPv6 table of %d words: %w", m.Words(), shmalloc.ErrNoMemory)
			}
		}
		m.Directory = append(m.Directory, number)
	}
	return nil
}

// mergeRows keeps constant results in the high index and one directory
// entry per page of each distinct split row.
func (m *PendingNet6) mergeRows(table *net6Table) (net6Join, error) {
	var rows partition
	var intersection classIntersection
	index := newHashIndex()
	seed := maphash.MakeSeed()
	err := m.sweep.Walk(m.regionValues, func(row uint32, cells []uint32) error {
		if bytes.Equal(valueBytes(cells[:len(cells)-1]), valueBytes(cells[1:])) {
			rows.Classes = append(rows.Classes, cells[0])
			return nil
		}
		start := len(table.Directory)
		if err := table.Append(cells); err != nil {
			return err
		}
		key := table.Directory[start:]
		hash := uint32(maphash.Bytes(seed, valueBytes(key)))
		number := index.Find(hash, func(candidate uint32) bool {
			offset := int(candidate) * len(key)
			return slices.Equal(key, table.Directory[offset:offset+len(key)])
		})
		if number == none {
			number = index.Add(hash)
			rows.First = append(rows.First, row)
			intersection.Add(cells)
		} else {
			table.Directory = table.Directory[:start]
		}
		rows.Classes = append(rows.Classes, Net6RowMark|number)
		return nil
	})
	return net6Join{Rows: rows, Columns: numberColumns(intersection.First)}, err
}

func (m *net6Table) Words() uint64 {
	entries := m.Entries
	if len(m.Pages) <= 1<<16 {
		entries = (entries + 1) / 2
	}
	return entries + uint64(len(m.Pages))*m.PageWords
}

// buildJoin reuses the directory from row comparison when no columns
// merged. Otherwise only representative rows contribute to the new pages.
func (m *PendingNet6) buildJoin(merge bool) (net6Join, error) {
	var plan net6Join
	rows, columns := m.sweep.RowCount, m.lo.ClassCount
	if rows == 0 {
		return plan, nil
	}
	table := newNet6Table()
	if merge {
		var err error
		plan, err = m.mergeRows(&table)
		if err != nil || len(plan.Rows.First) == 0 {
			return plan, err
		}
		rows, columns = uint32(len(plan.Rows.First)), uint32(len(plan.Columns.First))
		if columns != m.lo.ClassCount {
			table = newNet6Table()
		}
	}
	table.Entries = uint64(rows) * ((uint64(columns) + net6PageSize - 1) / net6PageSize)
	table.Available = uint64(shmalloc.FreeSize(m.entity.MemoryContext.BlockAllocator.Get())) / 4
	if table.Words() > table.Available {
		return plan, fmt.Errorf("IPv6 table of %d words: %w", table.Words(), shmalloc.ErrNoMemory)
	}
	if len(table.Directory) == 0 {
		table.Directory = make([]uint32, 0, table.Entries)
		first := plan.Rows.First
		err := m.sweep.Walk(m.regionValues, func(row uint32, cells []uint32) error {
			if merge {
				if len(first) == 0 || first[0] != row {
					return nil
				}
				first = first[1:]
				cells = plan.Columns.Project(cells)
			}
			return table.Append(cells)
		})
		if err != nil {
			return plan, err
		}
	}
	m.attr.Rows, m.attr.Columns = rows, columns
	return plan, table.Commit(m.attr, m.entity, leafName(m.name, "comb"))
}

// Commit writes pages backwards from the directory so the reader can
// address both with one pointer.
func (m *net6Table) Commit(attr *layout.ClassifyAttrNet6, entity *layout.CpEntity, name string) error {
	cursor, err := initCells(&attr.Comb.MemoryContext, &attr.Comb.Words, entity, name, m.Words())
	if err != nil {
		return err
	}
	attr.PageCount = uint32(len(m.Pages))
	if attr.PageCount > 1<<16 {
		attr.WidePages = 1
	} else {
		m.Directory = net6Pack(m.Directory)
	}
	if m.PageWords == net6PageSize {
		attr.WideClasses = 1
	}
	pool := sliceRows(cursor, attr.PageCount, uint32(m.PageWords))
	for page, number := range m.Pages {
		cells := page[:]
		if attr.WideClasses == 0 {
			cells = net6Pack(cells)
		}
		copy(pool[attr.PageCount-1-number], cells)
	}
	cursor = commitSliceRows(cursor, pool)
	cursor.Write(m.Directory)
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
