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
	// linkPointer is a relative pointer from a descriptor to the next one
	// its owner links, which only the dataplane follows.
	linkPointer
	// backPointer is a relative pointer from a descriptor to the link that
	// points at it, which only the SDK's builders follow.
	backPointer
	// extentPointer is a relative pointer to a descriptor's table of
	// extents, which only the SDK's builders and the dataplane follow.
	extentPointer
	// viewPointer is a raw pointer, which only the dataplane writes and
	// follows. Its target has no part in the layout and is not compared.
	viewPointer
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

const (
	ownedPath    = "yanet_shm::rel::owned::"
	boxPath      = ownedPath + "ShmBox"
	oldBoxPath   = "yanet_shm::rel::ShmBox"
	oldSlicePath = "yanet_shm::rel::ShmSlice"
	workerPath   = "yanet_sys::dp::worker::"
	recordPath   = "yanet_sys::dp::"
	vslicePath   = recordPath + "vslice::VSlice"
	// chunkTablePath is the per-worker chunk table of earlier SDKs, which
	// kept every worker's chunks in one table that no SDK reads now.
	chunkTablePath = workerPath + "ChunkTable"
	// oldChunksPath and oldRecordSlicePath are the descriptors earlier SDKs
	// kept in a component's record, which a VSlice replaces.
	oldChunksPath      = recordPath + "chunks::Chunks"
	oldRecordSlicePath = recordPath + "fields::Slice"
)

// descriptorPaths holds the paths of the descriptors that become shm.VSlice
// and shm.Slice: a record's run of values and an owned slice.
var descriptorPaths = map[string]bool{
	vslicePath:          true,
	ownedPath + "Slice": true,
}

// sdkContainers holds the SDK containers by their paths without generic
// arguments.
var sdkContainers = map[string]sdkContainer{
	ownedPath + "Single": {"Box", []namedContainerField{{"ptr", elementPointer}}},
	ownedPath + "Slice":  {"Slice", []namedContainerField{{"ptr", elementPointer}, {"len", count}}},
	workerPath + "Slot": {
		"PerWorker", []namedContainerField{{"slots", elementPointer}, {"workers", count}},
	},
	workerPath + "Region": {
		"PerWorkerSlice", []namedContainerField{{"regions", offsetPointer}, {"workers", count}, {"len", count}},
	},
	// The descriptor a component's record keeps for a borrowed slice, the
	// words of the dataplane's shm_vmap_desc.
	vslicePath: {"VSlice", []namedContainerField{
		{"next", linkPointer}, {"back", backPointer}, {"extents", extentPointer}, {"elem_len", count},
		{"abs_view", viewPointer},
	}},
}

// shapedField follows the wrapper's concrete descriptor. The logical
// shape may be unsized, and different families have equal-sized layouts.
func (m *rustFrontend) shapedField(typ *dwarf.StructType, info *rustType, family string, external *externalType) (storageType, error) {
	if typ.Kind != "struct" || info.Variant || len(info.Arguments) != 1 || len(typ.Field) != 1 {
		return nil, fmt.Errorf("%w: unexpected SDK wrapper %s", errUnsupportedStorage, info.Name)
	}
	field := typ.Field[0]
	descriptor, ok := unalias(field.Type).(*dwarf.StructType)
	inner := m.types.Metadata[descriptor]
	if !ok || field.Name != "layout" || field.ByteOffset != 0 || field.Type.Size() != typ.ByteSize || inner == nil || inner.Align != info.Align {
		return nil, fmt.Errorf("%w: unexpected layout in %s", errUnsupportedStorage, info.Name)
	}
	base, _, _ := strings.Cut(inner.Name, "<")
	// An external view of the wrapper cannot make the table current either.
	if base == chunkTablePath {
		return nil, fmt.Errorf("%w: obsolete %s in %s; rebuild the SDK layout target", errUnsupportedStorage, inner.Name, info.Name)
	}
	sdk, ok := sdkContainers[base]
	if !ok || !strings.HasPrefix(base, family) {
		return nil, fmt.Errorf("%w: unexpected descriptor %s in %s", errUnsupportedStorage, inner.Name, info.Name)
	}
	// The descriptor selects the storage. The wrapper must name the same
	// payload: the pointer and count alone cannot detect a wrong stride.
	if family == ownedPath {
		_, args := splitGeneric(inner.Name)
		if len(args) != 1 {
			return nil, fmt.Errorf("%w: unexpected box descriptor %s", errUnsupportedStorage, inner.Name)
		}
		// Both descriptors point to sized elements. Single<[T]> spells
		// the right outer shape but leaves nowhere to store the length.
		if _, rest, ok := cutRustSlice(args[0]); ok && rest == "" {
			return nil, fmt.Errorf("%w: unsized box element in %s", errUnsupportedStorage, inner.Name)
		}
		shape := args[0]
		if base == ownedPath+"Slice" {
			shape = "[" + shape + "]"
		}
		if info.Name != boxPath+"<"+shape+">" {
			return nil, fmt.Errorf("%w: %s does not describe %s", errUnsupportedStorage, inner.Name, info.Name)
		}
	}
	if external != nil {
		// An external view owns the payload representation, but its size
		// alone cannot distinguish swapped pointer and length words.
		if err := m.checkContainer(descriptor, inner, sdk, true); err != nil {
			return nil, err
		}
		m.remember(typ, external)
		return external, nil
	}
	value, err := m.lower(descriptor)
	if err != nil {
		return nil, err
	}
	if _, ok := value.(*containerType); !ok {
		return nil, fmt.Errorf("%w: expected an SDK container in %s", errUnsupportedStorage, info.Name)
	}
	m.remember(typ, value)
	return value, nil
}

// container records the declaration before following a possibly recursive element.
func (m *rustFrontend) container(typ *dwarf.StructType, info *rustType, layout memoryLayout, sdk sdkContainer) (storageType, error) {
	value := &containerType{memoryLayout: layout, Name: sdk.Name}
	m.remember(typ, value)
	if err := m.checkContainer(typ, info, sdk, false); err != nil {
		return nil, err
	}
	original, err := m.types.Read(info.Arguments[0])
	if err != nil {
		return nil, err
	}
	if value.Element, err = m.lower(original); err != nil {
		return nil, err
	}
	return value, nil
}

// checkContainer checks the descriptor words without following pointers
// into payloads supplied by another package.
func (m *rustFrontend) checkContainer(typ *dwarf.StructType, info *rustType, sdk sdkContainer, external bool) error {
	if typ.Kind != "struct" || typ.Incomplete || info.Variant || len(info.Arguments) != 1 || typ.ByteSize != int64(8*len(sdk.Fields)) || info.Align != 8 {
		return fmt.Errorf("%w: unexpected representation of %s", errUnsupportedStorage, info.Name)
	}
	// A pointer is matched to the element by its Rust type: the element can
	// have another definition still being lowered, which Load compares.
	argument := info.Name[strings.IndexByte(info.Name, '<')+1 : len(info.Name)-1]
	pointers := map[containerField]string{
		elementPointer: "yanet_shm::rel::RelPtr<" + argument + ">",
		offsetPointer:  "yanet_shm::rel::RelPtr<isize>",
		linkPointer:    "yanet_shm::rel::RelPtr<" + vslicePath + "<u8>>",
		backPointer:    "yanet_shm::rel::RelPtr<yanet_shm::rel::RelPtr<" + vslicePath + "<u8>>>",
		extentPointer:  "yanet_shm::rel::RelPtr<" + recordPath + "vslice::VMapExtent>",
	}
	idx := 0
	for _, field := range typ.Field {
		if field.Type.Size() == 0 {
			continue
		}
		if idx == len(sdk.Fields) || field.ByteOffset != int64(8*idx) || field.Name != sdk.Fields[idx].Name {
			return fmt.Errorf("%w: %s holds %s at %d", errUnsupportedStorage, info.Name, field.Name, field.ByteOffset)
		}
		kind := sdk.Fields[idx].Kind
		idx++
		word := unalias(field.Type)
		if kind == count {
			if _, ok := word.(*dwarf.UintType); !ok || word.Size() != 8 {
				return fmt.Errorf("%w: expected an unsigned count in %s.%s", errUnsupportedStorage, info.Name, field.Name)
			}
			continue
		}
		if kind == viewPointer {
			if _, ok := word.(*dwarf.PtrType); !ok || word.Size() != 8 {
				return fmt.Errorf("%w: expected a raw pointer in %s.%s", errUnsupportedStorage, info.Name, field.Name)
			}
			continue
		}
		pointer, ok := word.(*dwarf.StructType)
		identity := m.types.Metadata[word]
		if !ok || identity == nil || identity.Name != pointers[kind] {
			return fmt.Errorf("%w: unexpected pointer in %s.%s", errUnsupportedStorage, info.Name, field.Name)
		}
		// The shm container declares the links and the extent table itself,
		// so their targets stay unlowered.
		if external || kind == linkPointer || kind == backPointer || kind == extentPointer {
			if err := checkRelativePointer(pointer, identity); err != nil {
				return err
			}
			continue
		}
		lowered, err := m.lower(pointer)
		if err != nil {
			return err
		}
		if _, ok := lowered.(*relativePointer); !ok {
			return fmt.Errorf("%w: expected a relative pointer in %s.%s", errUnsupportedStorage, info.Name, field.Name)
		}
	}
	if idx != len(sdk.Fields) {
		return fmt.Errorf("%w: missing words in %s", errUnsupportedStorage, info.Name)
	}
	return nil
}

// checkRelativePointer checks the signed slot independently of its target.
func checkRelativePointer(typ *dwarf.StructType, info *rustType) error {
	if typ.Kind != "struct" || typ.Incomplete || info.Variant || len(info.Arguments) != 1 || typ.ByteSize != 8 || info.Align != 8 {
		return fmt.Errorf("%w: unexpected SDK relative pointer representation", errUnsupportedStorage)
	}
	found := false
	for _, field := range typ.Field {
		if field.Type.Size() == 0 {
			continue
		}
		_, signed := unalias(field.Type).(*dwarf.IntType)
		if found || !signed || field.ByteOffset != 0 || field.Type.Size() != 8 {
			return fmt.Errorf("%w: unexpected SDK relative pointer storage", errUnsupportedStorage)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("%w: missing SDK relative pointer storage", errUnsupportedStorage)
	}
	return nil
}
