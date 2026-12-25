//go:build linux && (amd64 || arm64)

package classify

import (
	"bytes"
	"fmt"
	"math"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const net6PageSize = uint64(layout.Net6PageSize)

type net6Page [net6PageSize]uint32

// net6Pages numbers distinct pages in order of first use. Both the
// directory entries and the page count must fit in 32 bits.
type net6Pages map[net6Page]uint32

// Intern returns the page number and whether this is its first use.
func (m net6Pages) Intern(part []uint32) (uint32, bool, error) {
	var page net6Page
	copy(page[:], part)
	if number, ok := m[page]; ok {
		return number, false, nil
	}
	if len(m) == math.MaxUint32 {
		return 0, false, fmt.Errorf("too many distinct IPv6 pages: %w", ErrInvalidRule)
	}
	number := uint32(len(m))
	m[page] = number
	return number, true, nil
}

// net6Rows visits the rows in order, reusing the cells on the next call.
type net6Rows func(write func([]uint32) error) error

// net6Join describes the table and the lookup values that address it.
//
// A nil map keeps the original numbering. A mapped row can name a
// direct class, even when no rows remain to store.
type net6Join struct {
	Rows, Columns     uint32
	RowMap, ColumnMap []uint32
	WriteRows         net6Rows
}

// mergeNet6Rows identifies interchangeable rows and columns in one
// sweep. A constant row resolves directly in the high-half index.
//
// The other rows are compared by exact sequences of shared page IDs,
// keeping the dense matrix out of both the heap and shared memory.
func mergeNet6Rows(rows net6Rows) (net6Join, error) {
	var vertical partition
	var intersection classIntersection
	pages := net6Pages{}
	seen := map[string]uint32{}
	var key []uint32
	err := rows(func(cells []uint32) error {
		if bytes.Equal(valueBytes(cells[:len(cells)-1]), valueBytes(cells[1:])) {
			vertical.Classes = append(vertical.Classes, cells[0])
			return nil
		}

		key = key[:0]
		for part := range slices.Chunk(cells, int(net6PageSize)) {
			number, _, err := pages.Intern(part)
			if err != nil {
				return err
			}
			key = append(key, number)
		}
		class, ok := seen[string(valueBytes(key))]
		if !ok {
			class = Net6RowMark | uint32(len(vertical.First))
			seen[string(valueBytes(key))] = class
			vertical.First = append(vertical.First, uint32(len(vertical.Classes)))
			intersection.Add(cells)
		}
		vertical.Classes = append(vertical.Classes, class)
		return nil
	})
	if err != nil {
		return net6Join{}, err
	}
	horizontal := numberColumns(intersection.First)

	// Representatives occur in ascending order on both axes. Reuse
	// the current row and write each representative just once.
	merged := func(write func([]uint32) error) error {
		first := vertical.First
		var idx uint32
		return rows(func(cells []uint32) error {
			row := idx
			idx++
			if len(first) == 0 || first[0] != row {
				return nil
			}
			first = first[1:]
			for column, original := range horizontal.First {
				cells[column] = cells[original]
			}
			return write(cells[:len(horizontal.First)])
		})
	}
	return net6Join{
		Rows:      uint32(len(vertical.First)),
		Columns:   uint32(len(horizontal.First)),
		RowMap:    vertical.Classes,
		ColumnMap: horizontal.Classes,
		WriteRows: merged,
	}, nil
}

// Commit writes the distinct pages immediately before the directory.
//
// Pages count backwards from the directory, starting at zero. One
// pointer then addresses both the directory and the pool, regardless
// of the size of either.
func (m net6Join) Commit(attr *layout.ClassifyAttrNet6, entity *layout.CpEntity, name string) error {
	stride := (uint64(m.Columns) + net6PageSize - 1) / net6PageSize
	entries := uint64(m.Rows) * stride
	available := uint64(shmalloc.FreeSize(entity.MemoryContext.BlockAllocator.Get())) / 4
	directoryWords := (entries + 1) / 2
	if directoryWords > available {
		return fmt.Errorf("IPv6 directory %q of %d entries: %w", name, entries, shmalloc.ErrNoMemory)
	}
	directory := make([]uint32, 0, entries)
	pages := net6Pages{}
	pageWords := net6PageSize / 2
	words := directoryWords
	err := m.WriteRows(func(cells []uint32) error {
		for part := range slices.Chunk(cells, int(net6PageSize)) {
			number, fresh, err := pages.Intern(part)
			if err != nil {
				return err
			}
			directory = append(directory, number)
			if !fresh {
				continue
			}
			if len(pages) > 1<<16 {
				directoryWords = entries
			}
			if pageWords < net6PageSize && slices.Max(part) > math.MaxUint16 {
				pageWords = net6PageSize
			}
			words = directoryWords + uint64(len(pages))*pageWords
			if words > available {
				return fmt.Errorf("IPv6 table %q of %d words: %w", name, words, shmalloc.ErrNoMemory)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	cursor, err := initNet6Array(&attr.Comb, entity, name, words)
	if err != nil {
		return err
	}
	attr.Rows, attr.Columns = m.Rows, m.Columns
	attr.PageCount = uint32(len(pages))
	if attr.PageCount > 1<<16 {
		attr.WidePages = 1
	} else {
		directory = net6Pack(directory)
	}
	if pageWords == net6PageSize {
		attr.WideClasses = 1
	}
	pool := sliceRows(cursor, attr.PageCount, uint32(pageWords))
	for page, number := range pages {
		cells := page[:]
		if attr.WideClasses == 0 {
			cells = net6Pack(cells)
		}
		copy(pool[attr.PageCount-1-number], cells)
	}
	cursor = commitSliceRows(cursor, pool)
	cursor.Write(directory)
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
