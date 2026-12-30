//go:build linux && (amd64 || arm64)

package decision

// A partition numbers columns that have agreed on every row so far.
// First holds one original column per class. Class zero always includes
// column zero, which also represents an absent transport header.
type partition struct {
	Class  []uint32
	First  []uint32
	Splits map[uint64]uint32
}

func newPartition(width int) partition {
	return partition{
		Class:  make([]uint32, width),
		First:  []uint32{0},
		Splits: map[uint64]uint32{},
	}
}

func (m *partition) Reset() {
	clear(m.Class)
	m.First = m.First[:1]
}

// Refine splits a class only where a column differs from its representative.
// The representative always retains its old class.
func (m *partition) Refine(row []uint32) {
	if len(m.First) == len(row) {
		return
	}
	clear(m.Splits)
	for column, value := range row {
		class := m.Class[column]
		if value == row[m.First[class]] {
			continue
		}
		key := uint64(class)<<32 | uint64(value)
		next, ok := m.Splits[key]
		if !ok {
			next = uint32(len(m.First))
			m.First = append(m.First, uint32(column))
			m.Splits[key] = next
		}
		m.Class[column] = next
	}
}

// An address row consists of a directory and its shared 256-word pages.
// Read one row at a time to avoid expanding the graph into a dense matrix.
type addressRows struct {
	Directory []uint32
	Pages     []uint32
	Width     int
}

func (m *Graph) addressRows(level int, count uint32) addressRows {
	return addressRows{Directory: m.Levels[level], Pages: m.Levels[level+1], Width: pageCount(count)}
}

func (m addressRows) Count() int {
	return len(m.Directory) / m.Width
}

func (m addressRows) Read(idx int, dst []uint32) {
	for page, offset := range m.Directory[idx*m.Width : (idx+1)*m.Width] {
		copy(dst[page*pageSize:], m.Pages[offset:offset+uint32(pageSize)])
	}
}

func (m addressRows) Project(idx int, columns, dst []uint32) {
	row := m.Directory[idx*m.Width : (idx+1)*m.Width]
	for pos, column := range columns {
		offset := row[column/uint32(pageSize)]
		dst[pos] = m.Pages[offset+column%uint32(pageSize)]
	}
}
