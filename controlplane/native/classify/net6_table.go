//go:build linux && (amd64 || arm64)

package classify

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const net6PageSize = 128

type net6Page [net6PageSize]uint32

// net6PageStride counts the pages of a row including the tail.
func net6PageStride(columns uint32) uint32 {
	return (columns + net6PageSize - 1) / net6PageSize
}

// net6Rows visits the rows in order, reusing the cells on the next call.
type net6Rows func(write func([]uint32) error) error

// mergeNet6Rows identifies interchangeable rows and columns in one
// sweep. A constant row resolves directly in the high-half index.
// The other rows are compared by exact sequences of shared page IDs,
// keeping the dense matrix out of both the heap and shared memory.
func mergeNet6Rows(attr *layout.ClassifyAttrNet6, rows net6Rows) (net6Rows, []uint32, []uint32, error) {
	var vertical partition
	var intersection classIntersection
	pages := map[net6Page]uint32{}
	seen := map[string]uint32{}
	var key []uint32
	err := rows(func(cells []uint32) error {
		if bytes.Equal(valueBytes(cells[:len(cells)-1]), valueBytes(cells[1:])) {
			vertical.Classes = append(vertical.Classes, cells[0])
			return nil
		}

		key = key[:0]
		for part := range slices.Chunk(cells, net6PageSize) {
			var page net6Page
			copy(page[:], part)
			number, ok := pages[page]
			if !ok {
				number = uint32(len(pages))
				pages[page] = number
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
		return nil, nil, nil, err
	}
	horizontal := numberColumns(intersection.First)
	attr.Rows, attr.Columns = uint32(len(vertical.First)), uint32(len(horizontal.First))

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
	return merged, vertical.Classes, horizontal.Classes, nil
}

var errNet6Dense = errors.New("the dense IPv6 table takes less space")

// buildNet6Table writes a directory of shared pages when it saves space
// and every row offset fits below the mark. Otherwise it streams dense rows.
func buildNet6Table(attr *layout.ClassifyAttrNet6, entity *layout.CpEntity, name string, rows net6Rows) error {
	dense := uint64(attr.Rows) * uint64(attr.Columns)
	entries := uint64(attr.Rows) * uint64(net6PageStride(attr.Columns))
	if entries <= Net6RowMark && net6PoolOffset(entries, false)+net6PageSize/2 < dense {
		err := buildNet6Pages(attr, entity, name, rows)
		if !errors.Is(err, errNet6Dense) {
			return err
		}
	}
	cursor, err := initNet6Array(&attr.Comb, entity, name, dense)
	if err != nil {
		return err
	}
	return rows(func(cells []uint32) error {
		cursor.Write(cells)
		return nil
	})
}

// net6PoolOffset returns the first word of the pool after the directory,
// aligned to 16 words.
func net6PoolOffset(entries uint64, wide bool) uint64 {
	if !wide {
		entries = (entries + 1) / 2
	}
	return (entries + 15) &^ 15
}

// buildNet6Pages keeps one copy of each distinct page as a map key. The
// directory records the numbers assigned in order of first use.
//
// The size can only grow as pages and classes widen. Stop as soon as the
// dictionary loses to a dense table or exceeds the available memory.
func buildNet6Pages(attr *layout.ClassifyAttrNet6, entity *layout.CpEntity, name string, rows net6Rows) error {
	dense := uint64(attr.Rows) * uint64(attr.Columns)
	entries := uint64(attr.Rows) * uint64(net6PageStride(attr.Columns))
	available := uint64(shmalloc.FreeSize(entity.MemoryContext.BlockAllocator.Get())) / 4
	if net6PoolOffset(entries, false) > available {
		return fmt.Errorf("IPv6 directory %q of %d entries: %w", name, entries, shmalloc.ErrNoMemory)
	}
	directory := make([]uint32, 0, entries)
	pages := map[net6Page]uint32{}
	pageWords := uint32(net6PageSize / 2)
	offset := net6PoolOffset(entries, false)
	var words uint64
	err := rows(func(cells []uint32) error {
		for part := range slices.Chunk(cells, net6PageSize) {
			var page net6Page
			copy(page[:], part)
			number, ok := pages[page]
			if !ok {
				number = uint32(len(pages))
				if number == 1<<16 {
					offset = net6PoolOffset(entries, true)
				}
				if pageWords < net6PageSize && slices.Max(part) > math.MaxUint16 {
					pageWords = net6PageSize
				}
				words = offset + uint64(number+1)*uint64(pageWords)
				if words >= dense {
					return errNet6Dense
				}
				if words > available {
					return fmt.Errorf("IPv6 table %q of %d words: %w", name, words, shmalloc.ErrNoMemory)
				}
				pages[page] = number
			}
			directory = append(directory, number)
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
	attr.PageCount = uint32(len(pages))
	if attr.PageCount > 1<<16 {
		attr.WidePages = 1
	} else {
		directory = net6Pack(directory)
	}
	cursor.Write(directory)
	for padding := int(offset) - len(directory); padding > 0; {
		padding -= len(cursor.Next(padding))
	}
	if pageWords == net6PageSize {
		attr.WideClasses = 1
	}
	pool := sliceRows(cursor, attr.PageCount, pageWords)
	for page, number := range pages {
		cells := page[:]
		if attr.WideClasses == 0 {
			cells = net6Pack(cells)
		}
		copy(pool[number], cells)
	}
	commitSliceRows(cursor, pool)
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
