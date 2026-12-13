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

// sdkContainers holds the SDK containers by their paths without generic
// arguments.
var sdkContainers = map[string]sdkContainer{
	"yanet_shm::rel::ShmBox":   {"Box", []namedContainerField{{"ptr", elementPointer}}},
	"yanet_shm::rel::ShmSlice": {"Slice", []namedContainerField{{"ptr", elementPointer}, {"len", count}}},
	"yanet_sys::dp::fields::PerWorker": {
		"PerWorker", []namedContainerField{{"slots", elementPointer}, {"workers", count}},
	},
	"yanet_sys::dp::fields::PerWorkerSlice": {
		"PerWorkerSlice", []namedContainerField{{"regions", offsetPointer}, {"workers", count}, {"len", count}},
	},
	"yanet_sys::dp::chunks::PerWorkerChunks": {
		"PerWorkerChunks",
		[]namedContainerField{{"table", offsetPointer}, {"workers", count}, {"len", count}, {"chunk_len", count}},
	},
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

// sdkContainerOf returns the SDK container a Rust type is an instance of.
func sdkContainerOf(name string) (sdkContainer, bool) {
	base, _, _ := strings.Cut(name, "<")
	sdk, ok := sdkContainers[base]
	return sdk, ok
}
