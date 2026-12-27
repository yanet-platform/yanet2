// Package xflatbuffers checks the structure of FlatBuffers messages.
package xflatbuffers

import "encoding/binary"

// MaxTableDepth bounds the number of tables on a path, including the root.
const MaxTableDepth = 64

// Table lists the fields the generated accessors can read.
type Table []Field

// Field describes a trusted slot in a table. For a vector, the type
// describes one element. Only inline values have a fixed size.
type Field struct {
	Slot     uint16
	Required bool
	Vector   bool

	Size   uint32
	Align  uint32
	String bool
	Table  *Table
	Union  map[byte]*Table
}

// Verify checks an unprefixed message against a trusted generated table.
// The caller must keep the bytes unchanged while the message is in use.
func Verify(buffer []byte, root Table) bool {
	// Bound repeated visits to shared tables and vectors without tracking
	// every offset or imposing an independent limit on the message size.
	m := verifier{buffer: buffer, remaining: uint64(len(buffer))}
	return m.table(root, 0, 0)
}

// VerifyStrict rejects additional slots at every depth for contracts in
// which applying a subset of a replacement would lose state. The schema
// must describe every slot, including any reserved ones.
func VerifyStrict(buffer []byte, root Table) bool {
	m := verifier{buffer: buffer, remaining: uint64(len(buffer)), strict: true}
	return m.table(root, 0, 0)
}

type verifier struct {
	strict    bool
	buffer    []byte
	remaining uint64
}

func (m *verifier) contains(position, size uint64) bool {
	return position <= uint64(len(m.buffer)) && size <= uint64(len(m.buffer))-position
}

func (m *verifier) word(position uint64) uint64 {
	return uint64(binary.LittleEndian.Uint32(m.buffer[position:]))
}

// follow resolves a forward reference to a table, string or vector header.
func (m *verifier) follow(position uint64) (uint64, bool) {
	if position%4 != 0 || !m.contains(position, 4) {
		return 0, false
	}
	distance := m.word(position)
	target := position + distance
	return target, distance >= 4 && target%4 == 0 && m.contains(target, 4)
}

func (m *verifier) table(fields Table, position uint64, depth int) bool {
	if depth >= MaxTableDepth || m.remaining == 0 {
		return false
	}
	m.remaining--
	base, ok := m.follow(position)
	if !ok {
		return false
	}

	// A shared vtable can precede or follow its table.
	start := uint64(int64(base) - int64(int32(m.word(base))))
	if start < 4 || start%2 != 0 || !m.contains(start, 4) {
		return false
	}
	length := uint64(binary.LittleEndian.Uint16(m.buffer[start:]))
	if length < 4 || length%2 != 0 || !m.contains(start, length) {
		return false
	}
	if m.strict && length > uint64(4+2*len(fields)) {
		return false
	}
	if start < base+4 && base < start+length {
		return false
	}
	size := uint64(binary.LittleEndian.Uint16(m.buffer[start+2:]))
	if size < 4 || !m.contains(base, size) {
		return false
	}
	slots := m.buffer[start : start+length]
	for _, field := range fields {
		// Go builders can share a vtable across different field widths.
		// The start must fit the declared size, the full value the buffer.
		offset := slotOffset(slots, field.Slot)
		if offset >= size || (offset == 0 && field.Required) {
			return false
		}
		if field.Union != nil {
			// A union's tag occupies the preceding slot. NONE has no payload.
			tagOffset := slotOffset(slots, field.Slot-2)
			var tag byte
			if tagOffset != 0 {
				if tagOffset < 4 || tagOffset >= size {
					return false
				}
				tag = m.buffer[base+tagOffset]
			}
			if tag == 0 {
				if offset != 0 {
					return false
				}
				continue
			}
			field.Table = field.Union[tag]
			if field.Table == nil || offset == 0 {
				return false
			}
		}
		if offset == 0 {
			continue
		}
		if offset < 4 || !m.value(field, base+offset, depth) {
			return false
		}
	}
	return true
}

// Trailing default fields may be omitted from the vtable.
func slotOffset(slots []byte, slot uint16) uint64 {
	if int(slot) >= len(slots) {
		return 0
	}
	return uint64(binary.LittleEndian.Uint16(slots[slot:]))
}

func (m *verifier) value(field Field, position uint64, depth int) bool {
	count := uint64(1)
	if field.Vector {
		header, ok := m.follow(position)
		if !ok {
			return false
		}
		count = m.word(header)
		position = header + 4
	}
	// Scalars and structs contain no references. Both factors fit in
	// 32 bits, including for a vector of inline structs.
	if field.Size != 0 {
		return position%uint64(field.Align) == 0 &&
			m.contains(position, count*uint64(field.Size))
	}
	if !m.contains(position, count*4) || count > m.remaining {
		return false
	}
	m.remaining -= count
	for range count {
		if field.String {
			header, ok := m.follow(position)
			if !ok {
				return false
			}
			end := header + 4 + m.word(header)
			if end >= uint64(len(m.buffer)) || m.buffer[end] != 0 {
				return false
			}
		} else if !m.table(*field.Table, position, depth+1) {
			return false
		}
		position += 4
	}
	return true
}
