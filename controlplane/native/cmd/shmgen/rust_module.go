package main

import (
	"debug/dwarf"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	moduleHeader = "yanet_shm::opaque::Opaque<yanet_sys::bindings::cp_module>"
	objectHeader = "yanet_shm::opaque::Opaque<yanet_sys::bindings::cp_object>"
	nativeLayout = "github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// readBinding identifies the plugin from its identity argument, since two
// plugins can share both the body and the complete allocation layout.
func (m *rustFrontend) readBinding(value *rustConstant, at uint64, binding *dwarf.StructType, kind string) error {
	info := m.types.Metadata[binding]
	if info == nil || !strings.HasPrefix(info.Name, "yanet_sdk::layout::Binding<") || len(info.Arguments) != 2 || !bindingField(binding, "facts") {
		return fmt.Errorf("%w: expected an SDK binding, got %s", errUnsupportedStorage, binding.StructName)
	}
	facts, err := m.types.Read(info.Arguments[1])
	if err != nil {
		return err
	}
	identity, ok := unalias(facts).(*dwarf.StructType)
	meta := m.types.Metadata[identity]
	if !ok || identity != unalias(binding.Field[0].Type) || meta == nil || !strings.HasPrefix(meta.Name, "yanet_sdk::layout::"+kind+"IdentityV1<") || !bindingField(identity, "name") {
		return fmt.Errorf("%w: expected %sIdentityV1 facts", errUnsupportedStorage, kind)
	}
	value.Identity, err = m.registrationType(meta)
	if err != nil {
		return err
	}
	name, ok := unalias(identity.Field[0].Type).(*dwarf.StructType)
	if !ok {
		return fmt.Errorf("%w: missing type string", errUnsupportedStorage)
	}
	text, err := m.text(at, name)
	if err != nil {
		return err
	}
	// CP_MODULE_TYPE_LEN and CP_OBJECT_TYPE_LEN include the terminating NUL.
	if len(text) == 0 || len(text) >= 80 || strings.ContainsRune(text, 0) || !utf8.ValidString(text) {
		return fmt.Errorf("%w: invalid %s type %q", errUnsupportedStorage, kind, text)
	}
	value.Constant.Text = text
	subject, err := m.types.Read(info.Arguments[0])
	if err != nil {
		return err
	}
	block, ok := unalias(subject).(*dwarf.StructType)
	if !ok {
		return fmt.Errorf("%w: expected a complete %sConfig", errUnsupportedStorage, kind)
	}
	value.Root, err = m.bindingRoot(block, kind)
	if err != nil || kind != "Module" {
		return err
	}
	value.Links, err = m.directLinks(block.Field[1].Type, value.Root.Fields[1].Type)
	return err
}

// registrationType reads the same nominal argument from an identity or
// ObjectLink. The two definitions may be in different compilation units.
func (m *rustFrontend) registrationType(info *rustType) (string, error) {
	if len(info.Arguments) != 1 {
		return "", fmt.Errorf("%w: expected one type argument for %s", errUnsupportedStorage, info.Name)
	}
	arg, err := m.types.Read(info.Arguments[0])
	if err != nil {
		return "", err
	}
	meta := m.types.Metadata[unalias(arg)]
	if meta == nil || meta.Name == "" {
		return "", fmt.Errorf("%w: unnamed registration in %s", errUnsupportedStorage, info.Name)
	}
	return meta.Name, nil
}

// The second field is a zero-sized marker. It holds no bytes in the ELF.
func bindingField(typ *dwarf.StructType, field string) bool {
	return typ.Kind == "struct" && typ.Size() == 16 && len(typ.Field) == 2 && typ.Field[0].Name == field &&
		typ.Field[0].ByteOffset == 0 && typ.Field[0].Type.Size() == typ.Size() && typ.Field[1].Type.Size() == 0
}

func (m *rustFrontend) bindingRoot(block *dwarf.StructType, kind string) (*recordType, error) {
	info := m.types.Metadata[block]
	path := "yanet_sys::dp::" + strings.ToLower(kind) + "::" + kind + "Config<"
	if info == nil || !strings.HasPrefix(info.Name, path) || len(info.Arguments) != 1 ||
		len(block.Field) != 2 || block.Field[0].Name != "header" || block.Field[0].ByteOffset != 0 || block.Field[1].Name != "body" {
		return nil, fmt.Errorf("%w: expected a complete %sConfig", errUnsupportedStorage, kind)
	}
	body, err := m.types.Read(info.Arguments[0])
	if err != nil {
		return nil, err
	}
	if unalias(body) != unalias(block.Field[1].Type) {
		return nil, fmt.Errorf("%w: %sConfig body differs from its type argument", errDefinitionsDisagree, kind)
	}
	storage, err := m.lower(block)
	if err != nil {
		return nil, err
	}
	root, ok := storage.(*recordType)
	if !ok || len(root.Fields) != 2 || root.Alignment > 64 || root.Size%root.Alignment != 0 {
		return nil, fmt.Errorf("%w: invalid %sConfig layout or empty body", errUnsupportedStorage, kind)
	}
	want := moduleHeader
	if kind == "Object" {
		want = objectHeader
	}
	header, ok := root.Fields[0].Type.(*externalType)
	if !ok || header.Identity != want || header.Name != "Cp"+kind || header.Package != nativeLayout {
		return nil, fmt.Errorf("%w: map %s to the native layout.Cp%s", errExternalPackage, want, kind)
	}
	// A packed field would be emitted as bytes rather than a typed loan.
	for _, field := range root.Fields {
		align := max(field.Type.Layout().Alignment, goAlignment(field.Type))
		if align > root.Alignment || field.Offset%align != 0 {
			return nil, fmt.Errorf("%w: misaligned %sConfig %s", errUnsupportedStorage, kind, field.Name)
		}
	}
	return root, nil
}

// directLinks leaves collections to the producer, which knows their order
// and can register all names with one LinkObjects call.
func (m *rustFrontend) directLinks(source dwarf.Type, body storageType) ([]objectLink, error) {
	const path = "yanet_sys::dp::fields::ObjectLink<"
	// An external view hides its fields. Do not silently drop a link or
	// assume an external package exposes the same Go selectors.
	if external, ok := body.(*externalType); ok {
		if strings.HasPrefix(external.Identity, path) {
			return nil, fmt.Errorf("%w: external ObjectLink body %s", errExternalPackage, external.Identity)
		}
		if block, ok := unalias(source).(*dwarf.StructType); ok {
			for _, field := range block.Field {
				if meta := m.types.Metadata[unalias(field.Type)]; meta != nil && strings.HasPrefix(meta.Name, path) {
					return nil, fmt.Errorf("%w: %s hides ObjectLink %s", errExternalPackage, external.Identity, field.Name)
				}
			}
		}
	}
	record, ok := body.(*recordType)
	if !ok {
		return nil, nil
	}
	if strings.HasPrefix(record.Identity, path) {
		target, err := m.linkTarget(record)
		if err != nil {
			return nil, err
		}
		return []objectLink{{Target: target}}, nil
	}
	var links []objectLink
	used := map[string]bool{}
	for _, field := range record.Fields {
		name := unique(used, viewFieldName(field.Name, field.Offset))
		if external, ok := field.Type.(*externalType); ok && strings.HasPrefix(external.Identity, path) {
			return nil, fmt.Errorf("%w: external ObjectLink %s", errExternalPackage, field.Name)
		}
		link, ok := field.Type.(*recordType)
		if !ok || !strings.HasPrefix(link.Identity, path) {
			continue
		}
		if record.Alignment < 8 || field.Offset%8 != 0 {
			return nil, fmt.Errorf("%w: misaligned ObjectLink %s", errUnsupportedStorage, field.Name)
		}
		target, err := m.linkTarget(link)
		if err != nil {
			return nil, err
		}
		links = append(links, objectLink{Field: name, Target: target})
	}
	return links, nil
}

func (m *rustFrontend) linkTarget(link *recordType) (string, error) {
	if link.Size != 8 || link.Alignment != 8 || len(link.Fields) != 1 || link.Fields[0].Name != "index" || link.Fields[0].Offset != 0 {
		return "", fmt.Errorf("%w: invalid %s", errUnsupportedStorage, link.Identity)
	}
	index, ok := link.Fields[0].Type.(*integerType)
	if !ok || index.Signed || index.Size != 8 {
		return "", fmt.Errorf("%w: invalid index in %s", errUnsupportedStorage, link.Identity)
	}
	var target string
	for _, offset := range m.types.Definitions[link.Identity] {
		typ, err := m.types.Read(offset)
		if err != nil {
			return "", err
		}
		arg, err := m.registrationType(m.types.Metadata[typ])
		if err != nil {
			return "", err
		}
		if target != "" && target != arg {
			return "", fmt.Errorf("%w: object target of %s", errDefinitionsDisagree, link.Identity)
		}
		target = arg
	}
	if target == "" {
		return "", fmt.Errorf("%w: %s", errNoDefinition, link.Identity)
	}
	return target, nil
}
