package main

import (
	"fmt"
	"slices"
	"strings"
)

const sdkPackage = "github.com/yanet-platform/yanet2/controlplane/native/sdk"

// A release rule belongs to a concrete external descriptor, not to the
// Go view, which other Rust types may share, except that the binder of a
// generic view's path covers every instance of the view.
type releaseEmitter struct {
	Binders map[string]externView
	Used    map[string]bool
	Imports map[string]string
	// Spell returns the Go type of a storage type, which the release of a
	// worker's record takes.
	Spell func(storageType) (string, error)
	// Entity is set once a release frees a run of values or calls a
	// binder, which take the owner's entity a run may be linked to.
	Entity bool
}

// place is a value the walk reaches: the Go expression of the value, or of
// a pointer to it when Pointer is set, and the path refusals name it by.
type place struct {
	Code    string
	Pointer bool
	Path    string
}

// Field returns the place of a field of the value.
func (m place) Field(name string) place {
	return place{Code: m.Code + "." + name, Path: m.Path + "." + name}
}

// Index returns the place of an element of the value, an array.
func (m place) Index(index string) place {
	return place{Code: m.Code + "[" + index + "]", Path: m.Path + "[" + index + "]"}
}

// Address returns the expression of the value's address.
func (m place) Address() string {
	if m.Pointer {
		return m.Code
	}
	return "&" + m.Code
}

// Method emits only the children. The owner checks references and destroys
// the native header and the allocation containing it.
func (m *releaseEmitter) Method(name string, root *recordType) (string, error) {
	m.Entity = false
	body, err := m.walk(root.Fields[1].Type, place{Code: "m.Body", Path: "m.Body"}, false, 0)
	if err != nil {
		return "", fmt.Errorf("release %s: %w", name, err)
	}
	var out strings.Builder
	if registration := root.Registration; registration.SuffixMode == "release" {
		fmt.Fprintf(&out, "var _ func(*%[1]s, *layout.MemoryContext) = (*%[1]s).Release\n\n", registration.Suffix)
		body += "m.Suffix.Release(ctx)\n"
	}
	fmt.Fprintf(&out, "// ReleaseResources releases children of a complete or partially built %s.\n", name)
	fmt.Fprintf(&out, "func (m *%s) ReleaseResources() {\n", name)
	if body != "" {
		out.WriteString("ctx := &m.Header.Entity.MemoryContext\n")
		if m.Entity {
			out.WriteString("entity := &m.Header.Entity\n")
		}
		out.WriteString(body)
	}
	out.WriteString("}\n")
	return out.String(), nil
}

// Flat elements may be uninitialized, inactive or mutated by workers.
// Check their types, including every alternative, without reading a value.
// A worker's record is no flat element: its descriptors own storage the
// release walks, worker by worker.
func (m *releaseEmitter) walk(typ storageType, at place, flat bool, depth int) (string, error) {
	switch value := typ.(type) {
	case *integerType, *floatType, *booleanType, *characterType, *bytesType, *enumType, *atomicType:
		return "", nil
	case *taggedType:
		for _, variant := range value.Variants {
			if _, err := m.walk(variant.Body, at.Field(variant.Name), true, depth); err != nil {
				return "", err
			}
		}
		return "", nil
	case *recordType:
		used := map[string]bool{}
		var steps []string
		for _, field := range value.Fields {
			child := at.Field(unique(used, viewFieldName(field.Name, field.Offset)))
			if field.Flexible || field.Hidden {
				return "", fmt.Errorf("%w: inaccessible field %s", errUnsupportedStorage, child.Path)
			}
			step, err := m.walk(field.Type, child, flat, depth)
			if err != nil {
				return "", err
			}
			if step != "" {
				if packedField(value, field) {
					return "", fmt.Errorf("%w: packed resource %s", errUnsupportedStorage, child.Path)
				}
				steps = append(steps, step)
			}
		}
		slices.Reverse(steps)
		return strings.Join(steps, ""), nil
	case *arrayType:
		index := fmt.Sprintf("idx%d", depth)
		step, err := m.walk(value.Element, at.Index(index), flat, depth+1)
		if err != nil || step == "" {
			return "", err
		}
		return fmt.Sprintf("for %[1]s := %[2]d; %[1]s >= 0; %[1]s-- {\n%[3]s}\n", index, value.Count-1, step), nil
	case *containerType:
		if flat {
			return "", fmt.Errorf("%w: %s owns %s inside a flat payload", errUnsupportedStorage, at.Path, value.Name)
		}
		if value.Name == "PerWorker" {
			return m.workers(value, at, depth)
		}
		var operation string
		switch value.Name {
		case "PerWorkerSlice":
			operation = "FreeRegions"
		case "VSlice":
			operation = "FreeVSlice"
		case "Slice":
			operation = "FreeSlice"
		default:
			return "", fmt.Errorf("%w: %s needs manual cleanup for %s", errUnsupportedStorage, at.Path, value.Name)
		}
		if _, err := m.walk(value.Element, place{Path: at.Path + "[]"}, true, depth); err != nil {
			return "", err
		}
		if value.Name == "Slice" && value.Element.Layout().Size == 0 {
			return "", fmt.Errorf("%w: %s has zero-sized slice elements", errUnsupportedStorage, at.Path)
		}
		m.Imports["sdk"] = sdkPackage
		if value.Name == "VSlice" {
			// A release cannot fail. The refusal of a descriptor the entity
			// does not link leaves its blocks to the entity's other owner.
			m.Entity = true
			return fmt.Sprintf("_ = sdk.FreeVSlice(ctx, entity, %s)\n", at.Address()), nil
		}
		return fmt.Sprintf("sdk.%s(ctx, %s)\n", operation, at.Address()), nil
	case *externalType:
		binder, key, ok := m.binder(value)
		if flat || !ok {
			return "", fmt.Errorf("%w: %s has unclassified external storage %s", errUnsupportedStorage, at.Path, value.Identity)
		}
		name := binder.Package[strings.LastIndexByte(binder.Package, '/')+1:]
		if name == "m" || name == "ctx" || name == "entity" || name == "record" && strings.HasPrefix(at.Code, "record") || strings.Contains(at.Code, "["+name+"]") {
			return "", fmt.Errorf("%w: %s shadows binder package %s", errExternalPackage, at.Path, binder.Package)
		}
		m.Used[key] = true
		m.Imports["-bind "+key] = binder.Package
		m.Entity = true
		// A plain call would silently discard a returned error.
		return fmt.Sprintf(
			"{\nvar release func(*layout.MemoryContext, *layout.CpEntity) = %s.%s(%s).Release\nrelease(ctx, entity)\n}\n",
			name, binder.Name, at.Address(),
		), nil
	default:
		return "", fmt.Errorf("%w: %s has no ownership rule for %T", errUnsupportedStorage, at.Path, typ)
	}
}

// workers releases a PerWorker: its slots alone when its element owns
// nothing, else each worker's record through sdk.FreePerWorker first.
func (m *releaseEmitter) workers(value *containerType, at place, depth int) (string, error) {
	record := place{Code: "record", Pointer: true, Path: at.Path + "[]"}
	step, err := m.walk(value.Element, record, false, depth)
	if err != nil {
		return "", err
	}
	m.Imports["sdk"] = sdkPackage
	if step == "" {
		return fmt.Sprintf("sdk.FreeSlots(ctx, %s)\n", at.Address()), nil
	}
	element, err := m.Spell(value.Element)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sdk.FreePerWorker(ctx, %s, func(ctx *layout.MemoryContext, record *%s) {\n%s})\n", at.Address(), element, step), nil
}

// binder returns the binder of an external view and the key it is bound
// by: its exact type, else for a generic view its path.
func (m *releaseEmitter) binder(value *externalType) (externView, string, bool) {
	if binder, ok := m.Binders[value.Identity]; ok {
		return binder, value.Identity, true
	}
	if len(value.Arguments) != 0 {
		if binder, ok := m.Binders[value.Base]; ok {
			return binder, value.Base, true
		}
	}
	return externView{}, "", false
}
