//go:build linux && (amd64 || arm64)

package classify

import (
	"fmt"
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
// the parent named name, as vline_init does, and returns its values for
// the caller to write every one of.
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

// freeVline releases a line's values and its memory context, as
// vline_free does; it is safe on a zeroed line.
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

// initValueTable allocates a table of vDim rows of hDim values in a child
// memory context of the entity's named name: its cells one virtual slice
// of the entity, row after row. It returns the rows of sliceRows for the
// caller to write every value of, then to pass to commitSliceRows.
//
// An entity without an agent keeps the slice in one block. A failure frees
// what the call allocated.
func initValueTable(table *layout.ValueTable, entity *layout.CpEntity, name string, vDim, hDim uint32) ([][]uint32, error) {
	parent := &entity.MemoryContext
	context := shmalloc.AllocNode[layout.MemoryContext](parent, 0)
	if context == nil {
		return nil, fmt.Errorf("value table %q of %d by %d: memory context: %w", name, vDim, hDim, shmalloc.ErrNoMemory)
	}
	shmalloc.ContextInitFrom(context, parent, name)
	table.MemoryContext.Set(context)
	table.VDim = vDim
	table.HDim = hDim

	slice := cellSlice(&table.Values)
	if err := sdk.BuildZeroedVSlice(context, entity, slice, uint64(vDim)*uint64(hDim)); err != nil {
		freeValueTable(table, entity)
		return nil, fmt.Errorf("value table %q of %d by %d: %w", name, vDim, hDim, err)
	}
	return sliceRows(slice, vDim, hDim), nil
}

// sliceRows returns the vDim rows of hDim cells a slice holds, in order,
// for the caller to write every value of, then to pass to commitSliceRows.
// A row inside one extent is that extent's cells, written in place. A row
// that crosses into the next extent is a row on the Go heap, which the
// commit copies in, so the heap holds at most one row per extent bound.
func sliceRows(slice *shm.VSlice[uint32], vDim, hDim uint32) [][]uint32 {
	rows := make([][]uint32, vDim)
	cursor := cellCursor{Extents: sliceExtents(slice)}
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

// commitSliceRows copies the rows sliceRows staged on the Go heap into the
// cells of the slice, across every extent bound each crosses.
func commitSliceRows(slice *shm.VSlice[uint32], rows [][]uint32) {
	cursor := cellCursor{Extents: sliceExtents(slice)}
	for _, row := range rows {
		for len(row) > 0 {
			run := cursor.Next(len(row))
			if unsafe.SliceData(run) != unsafe.SliceData(row) {
				copy(run, row)
			}
			row = row[len(run):]
		}
	}
}

// cellCursor walks the cells of a slice's extents in order.
type cellCursor struct {
	// Extents holds the cells of the extents after the current one.
	Extents [][]uint32
	// Cells holds the cells of the current extent the cursor has not
	// passed.
	Cells []uint32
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

// sliceExtents returns the cells of each extent of a slice, in order, the
// last one cut at the slice's cells.
func sliceExtents(slice *shm.VSlice[uint32]) [][]uint32 {
	if slice.ExtentCount == 0 {
		return nil
	}
	extents := unsafe.Slice(slice.Extents.Get(), slice.ExtentCount)
	out := make([][]uint32, len(extents))
	rest := slice.ElemLen
	for idx := range extents {
		count := min(extents[idx].Bytes/uint64(unsafe.Sizeof(uint32(0))), rest)
		out[idx] = unsafe.Slice((*uint32)(unsafe.Pointer(extents[idx].Block.Get())), count)
		rest -= count
	}
	return out
}

// freeValueTable releases a table's cells and its memory context, and
// unlinks a slice of several extents from the entity that owns the table.
// It is safe on a zeroed table.
func freeValueTable(table *layout.ValueTable, entity *layout.CpEntity) {
	freeTable(&table.MemoryContext, cellSlice(&table.Values), entity, "value table")
}

// freeTable releases the cells of a table and then its memory context in
// the slot, and unlinks a slice of several extents from the entity that
// owns the table. It is safe on the nil context of a zeroed table.
//
// A slice of several extents must be freed with the entity that links it,
// or the free panics with the refusal, as a misuse of the allocator does.
func freeTable(slot *shm.Ptr[layout.MemoryContext], cells *shm.VSlice[uint32], entity *layout.CpEntity, kind string) {
	context := slot.Get()
	if context == nil {
		return
	}
	if err := sdk.FreeVSlice(context, entity, cells); err != nil {
		panic(fmt.Errorf("classify: free a %s: %w", kind, err))
	}
	parent := context.Parent.Get()
	shmalloc.ContextFini(context)
	shmalloc.FreeNode(parent, context, 0)
	slot.Set(nil)
}
