package main

import (
	"debug/dwarf"
	"fmt"
	"strings"
)

// containerField is what one word of an SDK container holds.
type containerField int

const (
	// elementPointer is a relative pointer to the container's element.
	elementPointer containerField = iota
	// offsetPointer is a relative pointer to a table of signed offsets.
	offsetPointer
	// count is an unsigned word.
	count
)

// sdkContainer is a generic storage type of the SDK that the shared-memory
// package declares a container of the same layout for: Fields names its
// words in order.
type sdkContainer struct {
	Name   string
	Fields []namedContainerField
}

// namedContainerField is one word of an SDK container, by its Rust name.
type namedContainerField struct {
	Name string
	Kind containerField
}

const workerPath = "yanet_sys::dp::worker::"

// sdkContainers holds the SDK containers by their paths without generic
// arguments.
var sdkContainers = map[string]sdkContainer{
	"yanet_shm::rel::ShmBox":   {"Box", []namedContainerField{{"ptr", elementPointer}}},
	"yanet_shm::rel::ShmSlice": {"Slice", []namedContainerField{{"ptr", elementPointer}, {"len", count}}},
	workerPath + "Slot": {
		"PerWorker", []namedContainerField{{"slots", elementPointer}, {"workers", count}},
	},
	workerPath + "Region": {
		"PerWorkerSlice", []namedContainerField{{"regions", offsetPointer}, {"workers", count}, {"len", count}},
	},
	workerPath + "ChunkTable": {
		"PerWorkerChunks",
		[]namedContainerField{{"table", offsetPointer}, {"workers", count}, {"len", count}, {"chunk_len", count}},
	},
}

// workerField follows the concrete descriptor, not the logical shape.
// A slice or chunk shape has no fixed-size storage of its own.
func (m *rustFrontend) workerField(typ *dwarf.StructType, info *rustType) (storageType, error) {
	if typ.Kind != "struct" || info.Variant || len(info.Arguments) != 1 || len(typ.Field) != 1 {
		return nil, fmt.Errorf("%w: unexpected worker wrapper %s", errUnsupportedStorage, info.Name)
	}
	field := typ.Field[0]
	inner := m.types.Metadata[field.Type]
	if field.Name != "layout" || field.ByteOffset != 0 || field.Type.Size() != typ.ByteSize || inner == nil || inner.Align != info.Align {
		return nil, fmt.Errorf("%w: unexpected worker layout in %s", errUnsupportedStorage, info.Name)
	}
	base, _, _ := strings.Cut(inner.Name, "<")
	if _, ok := sdkContainers[base]; !ok || !strings.HasPrefix(base, workerPath) {
		return nil, fmt.Errorf("%w: unexpected worker descriptor %s", errUnsupportedStorage, inner.Name)
	}
	value, err := m.lower(field.Type)
	if err != nil {
		return nil, err
	}
	if _, ok := value.(*containerType); !ok {
		return nil, fmt.Errorf("%w: expected a worker container in %s", errUnsupportedStorage, info.Name)
	}
	m.remember(typ, value)
	return value, nil
}

// container lowers an instance of an SDK container to the shared-memory
// package's container of its element, after checking that the instance
// holds the container's words at their offsets.
func (m *rustFrontend) container(typ *dwarf.StructType, info *rustType, layout memoryLayout, sdk sdkContainer) (storageType, error) {
	var fields []*dwarf.StructField
	for _, field := range typ.Field {
		if field.Type.Size() != 0 {
			fields = append(fields, field)
		}
	}
	size := int64(8 * len(sdk.Fields))
	if len(info.Arguments) != 1 || typ.ByteSize != size || info.Align != 8 || len(fields) != len(sdk.Fields) {
		return nil, fmt.Errorf("%w: unexpected representation of %s", errUnsupportedStorage, info.Name)
	}
	value := &containerType{memoryLayout: layout, Name: sdk.Name}
	m.remember(typ, value)
	original, err := m.types.Read(info.Arguments[0])
	if err != nil {
		return nil, err
	}
	if value.Element, err = m.lower(original); err != nil {
		return nil, err
	}
	// A pointer is matched to the element by its Rust type: the element can
	// have another definition still being lowered, which Load compares.
	argument := info.Name[strings.IndexByte(info.Name, '<')+1 : len(info.Name)-1]
	pointers := map[containerField]string{
		elementPointer: "yanet_shm::rel::RelPtr<" + argument + ">",
		offsetPointer:  "yanet_shm::rel::RelPtr<isize>",
	}
	for idx, want := range sdk.Fields {
		field := fields[idx]
		if field.Name != want.Name || field.ByteOffset != int64(8*idx) {
			return nil, fmt.Errorf("%w: %s holds %s at %d, not %s", errUnsupportedStorage, info.Name, field.Name, field.ByteOffset, want.Name)
		}
		lowered, err := m.lower(field.Type)
		if err != nil {
			return nil, err
		}
		_, isPointer := lowered.(*relativePointer)
		word, isWord := lowered.(*integerType)
		matches := isWord && word.Size == 8 && !word.Signed
		if want.Kind != count {
			identity := m.types.Metadata[field.Type]
			matches = isPointer && identity != nil && identity.Name == pointers[want.Kind]
		}
		if !matches {
			return nil, fmt.Errorf("%w: %s.%s of unexpected storage", errUnsupportedStorage, info.Name, field.Name)
		}
	}
	return value, nil
}
