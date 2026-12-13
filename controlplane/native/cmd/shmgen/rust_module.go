package main

import (
	"debug/dwarf"
	"fmt"
	"strings"
	"unicode/utf8"
)

const moduleHeader = "yanet_shm::opaque::Opaque<yanet_sys::bindings::cp_module>"

// moduleBinding follows Binding<ModuleConfig<B>, ModuleIdentityV1<M>>.
// The two type parameters are independent: neither the body nor its layout
// identifies the module that registered the name.
func (m *rustFrontend) moduleBinding(value *rustConstant, at uint64, binding *dwarf.StructType) error {
	info := m.types.Metadata[binding]
	if info == nil || !strings.HasPrefix(info.Name, "yanet_sdk::layout::Binding<") || len(info.Arguments) != 2 || !bindingField(binding, "facts") {
		return fmt.Errorf("%w: expected an SDK module binding, got %s", errUnsupportedStorage, binding.StructName)
	}
	facts, err := m.types.Read(info.Arguments[1])
	if err != nil {
		return err
	}
	identity, ok := unalias(facts).(*dwarf.StructType)
	meta := m.types.Metadata[identity]
	if !ok || identity != unalias(binding.Field[0].Type) || meta == nil || !strings.HasPrefix(meta.Name, "yanet_sdk::layout::ModuleIdentityV1<") || len(meta.Arguments) != 1 || !bindingField(identity, "name") {
		return fmt.Errorf("%w: expected ModuleIdentityV1 facts", errUnsupportedStorage)
	}
	name, ok := unalias(identity.Field[0].Type).(*dwarf.StructType)
	if !ok {
		return fmt.Errorf("%w: missing module type string", errUnsupportedStorage)
	}
	moduleType, err := m.text(at, name)
	if err != nil {
		return err
	}
	// CP_MODULE_TYPE_LEN includes the terminating NUL.
	if len(moduleType) == 0 || len(moduleType) >= 80 || strings.ContainsRune(moduleType, 0) || !utf8.ValidString(moduleType) {
		return fmt.Errorf("%w: invalid module type %q", errUnsupportedStorage, moduleType)
	}
	value.Constant.Text = moduleType
	value.Identity = meta.Name
	subject, err := m.types.Read(info.Arguments[0])
	if err != nil {
		return err
	}
	value.Root, err = m.moduleRoot(unalias(subject))
	return err
}

// The second field is a zero-sized marker. It holds no bytes in the ELF.
func bindingField(typ *dwarf.StructType, field string) bool {
	return typ.Kind == "struct" && typ.Size() == 16 && len(typ.Field) == 2 && typ.Field[0].Name == field &&
		typ.Field[0].ByteOffset == 0 && typ.Field[0].Type.Size() == typ.Size() && typ.Field[1].Type.Size() == 0
}

func (m *rustFrontend) moduleRoot(subject dwarf.Type) (*recordType, error) {
	block, ok := subject.(*dwarf.StructType)
	info := m.types.Metadata[subject]
	if !ok || info == nil || !strings.HasPrefix(info.Name, "yanet_sys::dp::module::ModuleConfig<") || len(info.Arguments) != 1 ||
		len(block.Field) != 2 || block.Field[0].Name != "header" || block.Field[0].ByteOffset != 0 || block.Field[1].Name != "body" {
		return nil, fmt.Errorf("%w: expected a complete ModuleConfig", errUnsupportedStorage)
	}
	body, err := m.types.Read(info.Arguments[0])
	if err != nil {
		return nil, err
	}
	if unalias(body) != unalias(block.Field[1].Type) {
		return nil, fmt.Errorf("%w: ModuleConfig body differs from its type argument", errDefinitionsDisagree)
	}
	storage, err := m.lower(block)
	if err != nil {
		return nil, err
	}
	root, ok := storage.(*recordType)
	if !ok || len(root.Fields) == 0 || root.Alignment > 64 || root.Size%root.Alignment != 0 {
		return nil, fmt.Errorf("%w: invalid ModuleConfig layout", errUnsupportedStorage)
	}
	header, ok := root.Fields[0].Type.(*externalType)
	if !ok || header.Identity != moduleHeader || header.Name != "CpModule" || header.Package != "github.com/yanet-platform/yanet2/controlplane/native/layout" {
		return nil, fmt.Errorf("%w: map %s to the native layout.CpModule", errExternalPackage, moduleHeader)
	}
	// A packed field would be emitted as bytes rather than a CpModule.
	if root.Alignment < header.Alignment {
		return nil, fmt.Errorf("%w: misaligned ModuleConfig header", errUnsupportedStorage)
	}
	if align := m.types.Metadata[unalias(body)]; align != nil && (align.Align <= 0 || align.Align > root.Alignment || block.Field[1].ByteOffset%align.Align != 0) {
		return nil, fmt.Errorf("%w: misaligned ModuleConfig body", errUnsupportedStorage)
	}
	return root, nil
}
