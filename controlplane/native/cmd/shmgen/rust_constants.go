package main

import (
	"debug/dwarf"
	"debug/elf"
	"fmt"
	"strings"
)

// elfImage reads a binary's initialized data as the loader leaves it at
// load address zero: a word a relative relocation fills reads as the
// address it is relocated to.
type elfImage struct {
	file *elf.File
	// relocated holds the value of each word a relative relocation with an
	// explicit addend fills, by its address.
	relocated map[uint64]uint64
}

// newElfImage indexes the relative relocations of the binary's loaded
// relocation sections, of one of the 64-bit machines shmgen generates
// views for.
//
// A position-independent executable keeps the addend of each relative
// relocation in its .rela.dyn entry and leaves the word itself zero; a
// fixed or packed one keeps the address in the word, which reads as it is.
func newElfImage(file *elf.File) (*elfImage, error) {
	relative := map[elf.Machine]uint32{
		elf.EM_X86_64:  uint32(elf.R_X86_64_RELATIVE),
		elf.EM_AARCH64: uint32(elf.R_AARCH64_RELATIVE),
	}[file.Machine]
	m := &elfImage{file: file, relocated: map[uint64]uint64{}}
	for _, section := range file.Sections {
		if section.Type != elf.SHT_RELA || section.Flags&elf.SHF_ALLOC == 0 {
			continue
		}
		data, err := section.Data()
		if err != nil {
			return nil, err
		}
		// Elf64_Rela: the word's address, the symbol and type, the addend.
		for offset := 0; offset+24 <= len(data); offset += 24 {
			if uint32(file.ByteOrder.Uint64(data[offset+8:])) == relative {
				m.relocated[file.ByteOrder.Uint64(data[offset:])] = file.ByteOrder.Uint64(data[offset+16:])
			}
		}
	}
	return m, nil
}

// Read returns the size bytes at an address of a loaded section; those of
// a section the loader zeroes read as zero.
//
// A thread-local section is skipped: its addresses lay out the template
// each thread's copy is made from, and those of its zeroed part overlap
// the sections the loader maps after it.
func (m *elfImage) Read(address, size uint64) ([]byte, error) {
	for _, section := range m.file.Sections {
		if section.Flags&elf.SHF_ALLOC == 0 || section.Flags&elf.SHF_TLS != 0 || address < section.Addr || address-section.Addr > section.Size || size > section.Size-(address-section.Addr) {
			continue
		}
		if section.Type == elf.SHT_NOBITS {
			return make([]byte, size), nil
		}
		data, err := section.Data()
		if err != nil {
			return nil, err
		}
		start := address - section.Addr
		return data[start : start+size], nil
	}
	return nil, fmt.Errorf("%w: no loaded section holds %d bytes at %#x", errMalformedDWARF, size, address)
}

// Integer returns the unsigned integer of size bytes at an address.
func (m *elfImage) Integer(address uint64, size int64) (uint64, error) {
	data, err := m.Read(address, uint64(size))
	if err != nil {
		return 0, err
	}
	switch size {
	case 1:
		return uint64(data[0]), nil
	case 2:
		return uint64(m.file.ByteOrder.Uint16(data)), nil
	case 4:
		return uint64(m.file.ByteOrder.Uint32(data)), nil
	case 8:
		return m.file.ByteOrder.Uint64(data), nil
	}
	return 0, fmt.Errorf("%w: integer of %d bytes", errUnsupportedStorage, size)
}

// Address returns the address a DWARF location names when it is one
// DW_OP_addr and its word, as a static's is.
func (m *elfImage) Address(location []byte) (uint64, bool) {
	if len(location) != 9 || location[0] != 0x03 {
		return 0, false
	}
	return m.file.ByteOrder.Uint64(location[1:]), true
}

// Pointer returns the address a pointer word at an address holds once
// relocated.
func (m *elfImage) Pointer(address uint64) (uint64, error) {
	if value, ok := m.relocated[address]; ok {
		return value, nil
	}
	return m.Integer(address, 8)
}

// rustConstant retains the registration attached to a type string
// until all definitions of its static have been compared.
type rustConstant struct {
	Constant        constant
	Field, Identity string
	Root            *recordType
	Links           []objectLink
}

// staticConstants reads a static of integers, string slices and bindings.
func (m *rustFrontend) staticConstants(name string, offset dwarf.Offset) ([]rustConstant, error) {
	reader := m.types.Data.Reader()
	reader.Seek(offset)
	entry, err := reader.Next()
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, fmt.Errorf("%w: missing static %s", errMalformedDWARF, name)
	}
	location, _ := entry.Val(dwarf.AttrLocation).([]byte)
	address, ok := m.image.Address(location)
	if !ok {
		return nil, fmt.Errorf("%w: static %s has no fixed address", errUnsupportedStorage, name)
	}
	typeOffset, ok := entry.Val(dwarf.AttrType).(dwarf.Offset)
	if !ok {
		return nil, fmt.Errorf("%w: static %s has no type", errMalformedDWARF, name)
	}
	typ, err := m.types.Read(typeOffset)
	if err != nil {
		return nil, err
	}
	record, ok := typ.(*dwarf.StructType)
	if !ok || record.Kind != "struct" {
		return nil, fmt.Errorf("%w: static %s is no structure of constants", errUnsupportedStorage, name)
	}
	var values []rustConstant
	for _, field := range record.Field {
		// A tuple structure names its fields by position.
		if strings.HasPrefix(field.Name, "__") {
			return nil, fmt.Errorf("%w: constant %s.%s has no name", errUnsupportedStorage, name, field.Name)
		}
		item := rustConstant{Constant: constant{Name: camel(field.Name)}, Field: field.Name}
		value := &item.Constant
		at := address + uint64(field.ByteOffset)
		switch fieldType := unalias(field.Type).(type) {
		case *dwarf.IntType, *dwarf.UintType:
			_, signed := fieldType.(*dwarf.IntType)
			value.Type = &integerType{Size: fieldType.Size(), Signed: signed}
			if value.Value, err = m.image.Integer(at, fieldType.Size()); err != nil {
				return nil, fmt.Errorf("constant %s: %w", field.Name, err)
			}
		case *dwarf.StructType:
			if request, ok := m.bindings[field.Name]; ok {
				err = m.readBinding(&item, at, fieldType, request.Kind)
			} else {
				value.Text, err = m.text(at, fieldType)
			}
			if err != nil {
				return nil, fmt.Errorf("constant %s: %w", field.Name, err)
			}
		default:
			return nil, fmt.Errorf("%w: constant %s.%s of type %s", errUnsupportedStorage, name, field.Name, field.Type)
		}
		values = append(values, item)
	}
	return values, nil
}

// text reads the string a &str at an address refers to: a pointer to its
// bytes and their length.
func (m *rustFrontend) text(address uint64, typ *dwarf.StructType) (string, error) {
	if typ.StructName != "&str" || len(typ.Field) != 2 || typ.Field[0].Name != "data_ptr" || typ.Field[0].ByteOffset != 0 ||
		typ.Field[1].Name != "length" || typ.Field[1].ByteOffset != 8 || typ.ByteSize != 16 {
		return "", fmt.Errorf("%w: %s is no string slice", errUnsupportedStorage, typ.StructName)
	}
	pointer, err := m.image.Pointer(address)
	if err != nil {
		return "", err
	}
	length, err := m.image.Integer(address+8, 8)
	if err != nil {
		return "", err
	}
	if length == 0 {
		return "", nil
	}
	data, err := m.image.Read(pointer, length)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
