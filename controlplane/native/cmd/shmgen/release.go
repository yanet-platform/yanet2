package main

import (
	"fmt"
	"slices"
	"strings"
)

// A release rule belongs to a concrete external descriptor, not to the
// Go view, which other Rust types may share.
type releaseEmitter struct {
	Binders map[string]externView
	Used    map[string]bool
	Imports map[string]string
}

// Method emits only the children. The owner checks references and destroys
// the native header and the allocation containing it.
func (m *releaseEmitter) Method(name string, root *recordType) (string, error) {
	body, err := m.walk(root.Fields[1].Type, "m.Body", false, 0)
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
		out.WriteString(body)
	}
	out.WriteString("}\n")
	return out.String(), nil
}

// Flat elements may be uninitialized, inactive or mutated by workers.
// Check their types, including every alternative, without reading a value.
func (m *releaseEmitter) walk(typ storageType, path string, flat bool, depth int) (string, error) {
	switch value := typ.(type) {
	case *integerType, *floatType, *booleanType, *characterType, *bytesType, *enumType, *atomicType:
		return "", nil
	case *taggedType:
		for _, variant := range value.Variants {
			if _, err := m.walk(variant.Body, path+"."+variant.Name, true, depth); err != nil {
				return "", err
			}
		}
		return "", nil
	case *recordType:
		used := map[string]bool{}
		var steps []string
		for _, field := range value.Fields {
			name := unique(used, viewFieldName(field.Name, field.Offset))
			child := path + "." + name
			if field.Flexible || field.Hidden {
				return "", fmt.Errorf("%w: inaccessible field %s", errUnsupportedStorage, child)
			}
			step, err := m.walk(field.Type, child, flat, depth)
			if err != nil {
				return "", err
			}
			if step != "" {
				if packedField(value, field) {
					return "", fmt.Errorf("%w: packed resource %s", errUnsupportedStorage, child)
				}
				steps = append(steps, step)
			}
		}
		slices.Reverse(steps)
		return strings.Join(steps, ""), nil
	case *arrayType:
		index := fmt.Sprintf("idx%d", depth)
		step, err := m.walk(value.Element, path+"["+index+"]", flat, depth+1)
		if err != nil || step == "" {
			return "", err
		}
		return fmt.Sprintf("for %[1]s := %[2]d; %[1]s >= 0; %[1]s-- {\n%[3]s}\n", index, value.Count-1, step), nil
	case *containerType:
		if flat {
			return "", fmt.Errorf("%w: %s owns %s inside a flat payload", errUnsupportedStorage, path, value.Name)
		}
		var operation string
		switch value.Name {
		case "PerWorker":
			operation = "FreeSlots"
		case "PerWorkerSlice":
			operation = "FreeRegions"
		case "PerWorkerChunks":
			operation = "FreeChunks"
		case "Slice":
			operation = "FreeSlice"
		default:
			return "", fmt.Errorf("%w: %s needs manual cleanup for %s", errUnsupportedStorage, path, value.Name)
		}
		if _, err := m.walk(value.Element, path+"[]", true, depth); err != nil {
			return "", err
		}
		if value.Name == "Slice" && value.Element.Layout().Size == 0 {
			return "", fmt.Errorf("%w: %s has zero-sized slice elements", errUnsupportedStorage, path)
		}
		m.Imports["sdk"] = "github.com/yanet-platform/yanet2/controlplane/native/sdk"
		return fmt.Sprintf("sdk.%s(ctx, &%s)\n", operation, path), nil
	case *externalType:
		binder, ok := m.Binders[value.Identity]
		if flat || !ok {
			return "", fmt.Errorf("%w: %s has unclassified external storage %s", errUnsupportedStorage, path, value.Identity)
		}
		name := binder.Package[strings.LastIndexByte(binder.Package, '/')+1:]
		if name == "m" || name == "ctx" || strings.Contains(path, "["+name+"]") {
			return "", fmt.Errorf("%w: %s shadows binder package %s", errExternalPackage, path, binder.Package)
		}
		m.Used[value.Identity] = true
		m.Imports["-bind "+value.Identity] = binder.Package
		// A plain call would silently discard a returned error.
		return fmt.Sprintf("{\nvar release func(*layout.MemoryContext) = %s.%s(&%s).Release\nrelease(ctx)\n}\n", name, binder.Name, path), nil
	default:
		return "", fmt.Errorf("%w: %s has no ownership rule for %T", errUnsupportedStorage, path, typ)
	}
}
