//go:build linux && (amd64 || arm64)

package classify

import (
	"fmt"
	"slices"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// errLineMemory reports that the memory of a value line ran out.
var errLineMemory = fmt.Errorf("value line memory: %w", shmalloc.ErrNoMemory)

// initVline allocates a line of size values in a child memory context of
// the parent named name, and returns its values for the caller to write
// every one of.
//
// A failure frees what the call allocated.
func initVline(line *layout.Vline, parent *layout.MemoryContext, name string, size uint32) ([]uint32, error) {
	context := shmalloc.AllocNode[layout.MemoryContext](parent, 0)
	if context == nil {
		return nil, errLineMemory
	}
	shmalloc.ContextInitFrom(context, parent, name)
	line.MemoryContext.Set(context)
	line.Size = size
	line.Values.Set(nil)

	values, ok := shmalloc.AllocArray[uint32](context, uint64(size))
	if !ok {
		freeVline(line)
		return nil, errLineMemory
	}
	line.Values.Set(&values[0])
	return values, nil
}

// freeVline releases a line's values and its memory context. It is safe on
// a zeroed line.
func freeVline(line *layout.Vline) {
	context := line.MemoryContext.Get()
	if context == nil {
		return
	}
	shmalloc.FreeArray(context, registry.Slice(line.Values.Get(), uint64(line.Size)))
	line.Values.Set(nil)
	parent := context.Parent.Get()
	shmalloc.ContextFini(context)
	shmalloc.FreeNode(parent, context, 0)
	line.MemoryContext.Set(nil)
}

// cellSlice views a cell descriptor of a table as the virtual slice of
// cells it holds.
func cellSlice(desc *layout.ShmVmapDesc) *shm.VSlice[uint32] {
	return (*shm.VSlice[uint32])(unsafe.Pointer(desc))
}

// initCells allocates the words of a classifier in a child context.
// A failed allocation leaves neither a slice nor a child to free.
func initCells(
	slot *shm.Ptr[layout.MemoryContext], cells *layout.ShmVmapDesc,
	entity *layout.CpEntity, name string, words uint64,
) (cellCursor, error) {
	context := shmalloc.AllocNode[layout.MemoryContext](&entity.MemoryContext, 0)
	if context == nil {
		return cellCursor{}, fmt.Errorf("table %q: memory context: %w", name, shmalloc.ErrNoMemory)
	}
	build := sdk.ForEntity(entity).InitChild(context, name)
	slot.Set(context)
	slice := cellSlice(cells)
	if err := build.BuildZeroedVSlice(slice, words); err != nil {
		freeTable(slot, slice)
		return cellCursor{}, fmt.Errorf("table %q of %d words: %w", name, words, err)
	}
	return newCellCursor(slice), nil
}

// initValueTable returns rows ready to fill, staging only those that
// cross an extent boundary.
func initValueTable(table *layout.ValueTable, entity *layout.CpEntity, name string, vDim, hDim uint32) ([][]uint32, error) {
	cursor, err := initCells(&table.MemoryContext, &table.Values, entity, name, uint64(vDim)*uint64(hDim))
	if err != nil {
		return nil, err
	}
	table.VDim, table.HDim = vDim, hDim
	return sliceRows(cursor, vDim, hDim), nil
}

// sliceRows returns the vDim rows of hDim cells after a cursor, in order,
// for the caller to write every value of, then to pass to commitSliceRows
// with the same cursor.
//
// A row inside one extent is that extent's cells, written in place. A row
// that crosses into the next extent is a row on the Go heap, which the
// commit copies in, so the heap holds at most one row per extent bound.
func sliceRows(cursor cellCursor, vDim, hDim uint32) [][]uint32 {
	rows := make([][]uint32, vDim)
	for row := range rows {
		run := cursor.Next(int(hDim))
		if len(run) == int(hDim) {
			rows[row] = run
			continue
		}
		for rest := int(hDim) - len(run); rest > 0; rest -= len(run) {
			run = cursor.Next(rest)
		}
		rows[row] = make([]uint32, hDim)
	}
	return rows
}

// commitSliceRows copies staged rows across extent boundaries and returns
// the cursor just past the last row.
func commitSliceRows(cursor cellCursor, rows [][]uint32) cellCursor {
	for _, row := range rows {
		for len(row) > 0 {
			run := cursor.Next(len(row))
			if unsafe.SliceData(run) != unsafe.SliceData(row) {
				copy(run, row)
			}
			row = row[len(run):]
		}
	}
	return cursor
}

// cellCursor walks the cells of a slice's extents in order.
//
// A copy walks on from the same cell and leaves the original where it is.
type cellCursor struct {
	// Extents holds the cells of the extents after the current one.
	Extents [][]uint32
	// Cells holds the cells of the current extent the cursor has not
	// passed.
	Cells []uint32
}

// newCellCursor returns a cursor before the first cell of a slice.
func newCellCursor(slice *shm.VSlice[uint32]) cellCursor {
	return cellCursor{Extents: slices.Collect(sdk.VSliceExtents(slice))}
}

// Next returns up to count cells after the cursor, all within one extent,
// and moves past them. The cells must not run out before the count does.
func (m *cellCursor) Next(count int) []uint32 {
	if count == 0 {
		return nil
	}
	if len(m.Cells) == 0 {
		m.Cells, m.Extents = m.Extents[0], m.Extents[1:]
	}
	count = min(count, len(m.Cells))
	run := m.Cells[:count:count]
	m.Cells = m.Cells[count:]
	return run
}

// Read borrows a contiguous run, copying only across extent boundaries.
func (m *cellCursor) Read(count int) []uint32 {
	run := m.Next(count)
	if len(run) == count {
		return run
	}
	cells := make([]uint32, count)
	for filled := copy(cells, run); filled < count; {
		filled += copy(cells[filled:], m.Next(count-filled))
	}
	return cells
}

// Write copies consecutive words into the slice across extent boundaries.
func (m *cellCursor) Write(words []uint32) {
	for len(words) != 0 {
		run := m.Next(len(words))
		words = words[copy(run, words):]
	}
}

// freeValueTable releases a table's cells and its memory context. It is safe
// on a zeroed table.
func freeValueTable(table *layout.ValueTable) {
	freeTable(&table.MemoryContext, cellSlice(&table.Values))
}

// freeTable releases the cells of a table and then its memory context in
// the slot. It is safe on the nil context of a zeroed table.
func freeTable(slot *shm.Ptr[layout.MemoryContext], cells *shm.VSlice[uint32]) {
	context := slot.Get()
	if context == nil {
		return
	}
	sdk.FreeVSlice(context, cells)
	parent := context.Parent.Get()
	shmalloc.ContextFini(context)
	shmalloc.FreeNode(parent, context, 0)
	slot.Set(nil)
}
